package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const (
	maxUsersPerQuery     = 100
	maxProbePerQuery     = 60
	businessProfileDelay = 2500 * time.Millisecond
	businessProbeDelay   = 4 * time.Second
	usersRequestTimeout  = 10 * time.Minute
	iqTimeout            = 20 * time.Second
	upstreamCooldown     = 15 * time.Minute
	maxRequestBody       = 1 << 20
	iqNotFound           = 404

	stopCancelled    = "cancelled"
	stopUpstream     = "upstream error"
	stopNotConnected = "not connected"
)

var (
	phoneUserPattern = regexp.MustCompile(`^\d{6,15}$`)
	errNoProfileNode = errors.New("business_profile response has no profile node")

	// upstreamMu lets only one user lookup talk to WhatsApp at a time, so callers cannot multiply the query rate.
	upstreamMu sync.Mutex
	// cooldownUntil (unix nanoseconds) refuses new lookups for a while after an unexpected upstream error.
	cooldownUntil atomic.Int64
)

type userInfoResult struct {
	JID             string            `json:"jid"`
	LID             string            `json:"lid,omitempty"`
	About           string            `json:"about,omitempty"`
	HasPicture      bool              `json:"has_picture"`
	DeviceCount     int               `json:"device_count"`
	IsBusiness      bool              `json:"is_business"`
	VerifiedName    string            `json:"verified_name,omitempty"`
	BusinessFields  map[string]string `json:"business_fields,omitempty"`
	BusinessWebsite []string          `json:"business_websites,omitempty"`
	ProfileMissing  bool              `json:"profile_missing,omitempty"`
	BusinessError   string            `json:"business_error,omitempty"`
}

// registerUserHandlers adds read-only user lookups to the REST API. Both endpoints accept only local
// JSON callers, run one at a time (429 while another runs) and refuse work for 15 min after an
// unexpected upstream error (503 with Retry-After). A response cut short carries the headers
// X-Partial-Result: true and X-Stop-Reason.
//
//	POST /api/users-info  {"jids": ["420...@s.whatsapp.net", ...], "business_profiles": true}
//	  -> one batched usync query (max 100 JIDs) for about, picture, devices and verified business name;
//	     with business_profiles, one business-profile query per business account, paced 2.5 s apart.
//	POST /api/business-profiles {"jids": [...]}
//	  -> probes every JID (max 60) for a business profile, 4 s apart. usync no longer flags business
//	     accounts reliably, so this is the only detection path. 404 means "not a business".
func registerUserHandlers(client *whatsmeow.Client) {
	http.HandleFunc("/api/users-info", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JIDs             []string `json:"jids"`
			BusinessProfiles bool     `json:"business_profiles"`
		}
		jids, release, ok := acceptLookup(w, r, &req, func() []string { return req.JIDs }, maxUsersPerQuery)
		if !ok {
			return
		}
		defer release()
		ctx, cancel := context.WithTimeout(r.Context(), usersRequestTimeout)
		defer cancel()
		infos, err := client.GetUserInfo(ctx, jids)
		if err != nil {
			if ctx.Err() == nil {
				tripCooldown()
			}
			http.Error(w, "GetUserInfo failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		results := make([]userInfoResult, 0, len(jids))
		for _, jid := range jids {
			if info, found := infos[jid]; found {
				results = append(results, toUserInfoResult(jid, info))
			} else {
				results = append(results, userInfoResult{JID: jid.String()})
			}
		}
		if req.BusinessProfiles {
			stop := fillBusinessProfiles(ctx, client, results)
			markPartial(w, stop)
			if last := &results[len(results)-1]; stop != "" && last.BusinessError == "" {
				last.BusinessError = "partial: " + stop
			}
		}
		writeJSON(w, results)
	})

	http.HandleFunc("/api/business-profiles", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JIDs []string `json:"jids"`
		}
		jids, release, ok := acceptLookup(w, r, &req, func() []string { return req.JIDs }, maxProbePerQuery)
		if !ok {
			return
		}
		defer release()
		ctx, cancel := context.WithTimeout(r.Context(), usersRequestTimeout)
		defer cancel()
		results, stop := probeBusinessProfiles(ctx, client, jids)
		markPartial(w, stop)
		writeJSON(w, results)
	})
}

// acceptLookup checks method, caller, content type, cooldown and the single-flight lock, then decodes
// and validates the JIDs. On success the caller must call release when the lookup ends.
func acceptLookup(w http.ResponseWriter, r *http.Request, req any, jidsOf func() []string, limit int) ([]types.JID, func(), bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return nil, nil, false
	}
	if !isLocalHost(r.Host) {
		http.Error(w, "Forbidden host", http.StatusForbidden)
		return nil, nil, false
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return nil, nil, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody)).Decode(req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
		}
		return nil, nil, false
	}
	jids, msg := parsePhoneJIDs(jidsOf(), limit)
	if msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return nil, nil, false
	}
	if refuseDuringCooldown(w) {
		return nil, nil, false
	}
	if !upstreamMu.TryLock() {
		http.Error(w, "another user lookup is running", http.StatusTooManyRequests)
		return nil, nil, false
	}
	// A lookup that just finished may have tripped the cooldown between the check above and the lock.
	if refuseDuringCooldown(w) {
		upstreamMu.Unlock()
		return nil, nil, false
	}
	return jids, upstreamMu.Unlock, true
}

func refuseDuringCooldown(w http.ResponseWriter) bool {
	until := cooldownUntil.Load()
	if until <= time.Now().UnixNano() {
		return false
	}
	wait := time.Until(time.Unix(0, until)).Round(time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())))
	http.Error(w, "upstream cooldown after an error, retry in "+wait.String(), http.StatusServiceUnavailable)
	return true
}

func isLocalHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func tripCooldown() {
	cooldownUntil.Store(time.Now().Add(upstreamCooldown).UnixNano())
}

func markPartial(w http.ResponseWriter, stop string) {
	if stop == "" {
		return
	}
	w.Header().Set("X-Partial-Result", "true")
	w.Header().Set("X-Stop-Reason", stop)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func parsePhoneJIDs(raw []string, limit int) ([]types.JID, string) {
	if len(raw) == 0 || len(raw) > limit {
		return nil, fmt.Sprintf("jids must contain 1 to %d entries", limit)
	}
	seen := make(map[types.JID]bool, len(raw))
	jids := make([]types.JID, 0, len(raw))
	for _, s := range raw {
		jid, err := types.ParseJID(s)
		if err != nil || jid.Server != types.DefaultUserServer || !phoneUserPattern.MatchString(jid.User) {
			return nil, "every jid must be a phone JID (digits@s.whatsapp.net): " + s
		}
		jid = jid.ToNonAD()
		if seen[jid] {
			// Rejected rather than dropped: callers compare len(results) with len(jids) to detect a cut-short run.
			return nil, "duplicate jid: " + s
		}
		seen[jid] = true
		jids = append(jids, jid)
	}
	return jids, ""
}

func toUserInfoResult(jid types.JID, info types.UserInfo) userInfoResult {
	res := userInfoResult{
		JID:         jid.String(),
		About:       info.Status,
		HasPicture:  info.PictureID != "",
		DeviceCount: len(info.Devices),
	}
	if !info.LID.IsEmpty() {
		res.LID = info.LID.String()
	}
	if info.VerifiedName != nil {
		res.IsBusiness = true
		if info.VerifiedName.Details != nil {
			res.VerifiedName = info.VerifiedName.Details.GetVerifiedName()
		}
	}
	return res
}

// probeBusinessProfiles queries every JID; the first unexpected error or a cancel ends the run.
func probeBusinessProfiles(ctx context.Context, client *whatsmeow.Client, jids []types.JID) ([]userInfoResult, string) {
	results := make([]userInfoResult, 0, len(jids))
	for i, jid := range jids {
		if i > 0 && !sleepCtx(ctx, businessProbeDelay) {
			return results, stopCancelled
		}
		res := userInfoResult{JID: jid.String()}
		stop := lookupBusiness(ctx, client, jid, &res)
		results = append(results, res)
		if stop != "" {
			return results, stop
		}
	}
	return results, ""
}

// fillBusinessProfiles queries only accounts usync flagged as business, with the same stop rules.
// usync now rarely sets that flag, so this finds few profiles; /api/business-profiles probes every JID.
func fillBusinessProfiles(ctx context.Context, client *whatsmeow.Client, results []userInfoResult) string {
	first := true
	for i := range results {
		if !results[i].IsBusiness {
			continue
		}
		if !first && !sleepCtx(ctx, businessProfileDelay) {
			results[i].BusinessError = stopCancelled
			return stopCancelled
		}
		first = false
		jid, err := types.ParseJID(results[i].JID)
		if err != nil {
			results[i].BusinessError = "invalid jid: " + err.Error()
			continue
		}
		if stop := lookupBusiness(ctx, client, jid, &results[i]); stop != "" {
			return stop
		}
	}
	return ""
}

// lookupBusiness fills res from one business-profile query and returns a stop reason when the run must end.
// 404 and a missing profile node mean "no business profile"; anything else unexpected trips the cooldown.
func lookupBusiness(ctx context.Context, client *whatsmeow.Client, jid types.JID, res *userInfoResult) string {
	fields, websites, err := rawBusinessProfile(ctx, client, jid)
	var iqErr *whatsmeow.IQError
	switch {
	case err == nil:
		res.IsBusiness = res.IsBusiness || len(fields) > 0 || len(websites) > 0
		res.BusinessFields = fields
		res.BusinessWebsite = websites
	case errors.As(err, &iqErr) && iqErr.Code == iqNotFound:
	case errors.Is(err, errNoProfileNode):
		res.ProfileMissing = true
	case ctx.Err() != nil:
		res.BusinessError = stopCancelled
		return stopCancelled
	case errors.Is(err, whatsmeow.ErrNotConnected):
		// A dropped socket says nothing about rate limits, so it ends the run without a cooldown.
		res.BusinessError = err.Error()
		return stopNotConnected
	default:
		res.BusinessError = err.Error()
		tripCooldown()
		return stopUpstream
	}
	return ""
}

// rawBusinessProfile sends the same IQ as whatsmeow's GetBusinessProfile but keeps every simple field
// of the profile node (description, website, email, address, ...), which the parsed struct drops.
// NoRetry: a failed probe must not be resent silently.
func rawBusinessProfile(ctx context.Context, client *whatsmeow.Client, jid types.JID) (map[string]string, []string, error) {
	resp, err := client.DangerousInternals().SendIQ(ctx, whatsmeow.DangerousInfoQuery{
		Type:      whatsmeow.DangerousInfoQueryType("get"),
		To:        types.ServerJID,
		Namespace: "w:biz",
		Timeout:   iqTimeout,
		NoRetry:   true,
		Content: []waBinary.Node{{
			Tag:   "business_profile",
			Attrs: waBinary.Attrs{"v": "244"},
			Content: []waBinary.Node{{
				Tag:   "profile",
				Attrs: waBinary.Attrs{"jid": jid},
			}},
		}},
	})
	if err != nil {
		return nil, nil, err
	}
	bp, ok := resp.GetOptionalChildByTag("business_profile")
	if !ok {
		return nil, nil, fmt.Errorf("business_profile missing in response")
	}
	profile, ok := bp.GetOptionalChildByTag("profile")
	if !ok {
		return nil, nil, errNoProfileNode
	}
	fields, websites := parseProfileNode(profile)
	return fields, websites, nil
}

func parseProfileNode(profile waBinary.Node) (map[string]string, []string) {
	fields := map[string]string{}
	var websites []string
	for _, child := range profile.GetChildren() {
		switch child.Tag {
		case "website":
			if b, ok := child.Content.([]byte); ok && len(b) > 0 {
				websites = append(websites, string(b))
			}
		case "categories":
			names := ""
			for _, cat := range child.GetChildren() {
				if b, ok := cat.Content.([]byte); ok {
					if names != "" {
						names += ", "
					}
					names += string(b)
				}
			}
			if names != "" {
				fields["categories"] = names
			}
		default:
			if b, ok := child.Content.([]byte); ok && len(b) > 0 {
				fields[child.Tag] = string(b)
			}
		}
	}
	return fields, websites
}
