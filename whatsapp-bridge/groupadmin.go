package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// registerGroupAdminHandlers adds community and group administration endpoints:
//
//	POST /api/group-meta          {"jid"} -> community flags + every raw child tag of the group node (read-only)
//	POST /api/group-subgroups     {"jid"} -> sub-groups of a community parent (read-only)
//	POST /api/group-invite-link   {"jid", "reset": false} -> invite link (reset=true revokes the old one)
//	POST /api/group-participants  {"jid", "phones": ["420..."], "action": "add|promote|demote|remove"}
//	POST /api/group-settings      {"jid", "member_add_mode"?: "admin_add|all_member_add", "join_approval"?: bool, "announce"?: bool, "locked"?: bool}
//	POST /api/group-add-or-invite {"jid", "phone"} -> add, or native invite card when privacy refuses (403)
//	POST /api/group-create-sub    {"jid": parent, "name", "hidden": bool} -> new empty sub-group (admin_add, join approval on)
//
// Writes return per-item results; a nil transport error is not success, read "error" per participant.
func registerGroupAdminHandlers(client *whatsmeow.Client) {
	http.HandleFunc("/api/group-meta", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID string `json:"jid"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		meta, err := fetchGroupMeta(ctx, client, jid)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, meta)
	})

	http.HandleFunc("/api/group-subgroups", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID string `json:"jid"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		subs, err := client.GetSubGroups(ctx, jid)
		if err != nil {
			http.Error(w, "GetSubGroups failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		type subResult struct {
			JID               string `json:"jid"`
			Name              string `json:"name"`
			IsDefaultSubGroup bool   `json:"is_default_sub_group"`
		}
		out := make([]subResult, 0, len(subs))
		for _, s := range subs {
			out = append(out, subResult{JID: s.JID.String(), Name: s.Name, IsDefaultSubGroup: s.IsDefaultSubGroup})
		}
		writeJSON(w, out)
	})

	http.HandleFunc("/api/group-invite-link", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID   string `json:"jid"`
			Reset bool   `json:"reset"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		link, err := client.GetGroupInviteLink(ctx, jid, req.Reset)
		if err != nil {
			http.Error(w, "GetGroupInviteLink failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]string{"jid": jid.String(), "link": link})
	})

	http.HandleFunc("/api/group-participants", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID    string   `json:"jid"`
			Phones []string `json:"phones"`
			Action string   `json:"action"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		action, err := parseParticipantAction(req.Action)
		if err != nil || len(req.Phones) == 0 || len(req.Phones) > maxParticipantChanges {
			http.Error(w, fmt.Sprintf("action must be add|promote|demote|remove and phones must have 1-%d items", maxParticipantChanges), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		own := ""
		if client.Store.ID != nil {
			own = client.Store.ID.User
		}
		seen := map[string]bool{}
		targets := make([]types.JID, 0, len(req.Phones))
		for _, phone := range req.Phones {
			if !isDigits(phone) {
				http.Error(w, "phones must be digits only with country code: "+phone, http.StatusBadRequest)
				return
			}
			if phone == own && action != whatsmeow.ParticipantChangeAdd {
				http.Error(w, "refusing to change the bridge account's own membership", http.StatusBadRequest)
				return
			}
			if seen[phone] {
				continue
			}
			seen[phone] = true
			targets = append(targets, preferLID(ctx, client, types.NewJID(phone, types.DefaultUserServer)))
		}
		res, err := client.UpdateGroupParticipants(ctx, jid, targets, action)
		if err != nil {
			http.Error(w, "UpdateGroupParticipants failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		type itemResult struct {
			JID         string `json:"jid"`
			PhoneNumber string `json:"phone_number,omitempty"`
			LID         string `json:"lid,omitempty"`
			Error       int    `json:"error"`
			InviteCode  string `json:"invite_code,omitempty"`
		}
		out := make([]itemResult, 0, len(res))
		for _, p := range res {
			item := itemResult{JID: p.JID.String(), PhoneNumber: p.PhoneNumber.String(), LID: p.LID.String(), Error: p.Error}
			if p.AddRequest != nil {
				item.InviteCode = p.AddRequest.Code
			}
			out = append(out, item)
		}
		writeJSON(w, map[string]any{"jid": jid.String(), "action": req.Action, "results": out})
	})

	http.HandleFunc("/api/group-unlink", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Parent string `json:"jid"`
			Child  string `json:"child"`
		}
		parent, ok := decodeGroupRequest(w, r, &req, func() string { return req.Parent })
		if !ok {
			return
		}
		child, err := types.ParseJID(req.Child)
		if err != nil || child.Server != types.GroupServer {
			http.Error(w, "child must be a group JID (...@g.us)", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		if err := client.UnlinkGroup(ctx, parent, child); err != nil {
			http.Error(w, "UnlinkGroup failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]string{"parent": parent.String(), "unlinked": child.String()})
	})

	// Community toggles whatsmeow has no setter for; only allowlisted empty tags are sent.
	http.HandleFunc("/api/group-toggle", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID string `json:"jid"`
			Tag string `json:"tag"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		if !allowedToggleTags[req.Tag] {
			http.Error(w, "tag not allowlisted: "+req.Tag, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		_, err := client.DangerousInternals().SendIQ(ctx, whatsmeow.DangerousInfoQuery{
			Namespace: "w:g2",
			Type:      "set",
			To:        jid,
			Content:   []waBinary.Node{{Tag: req.Tag}},
		})
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
		}
		writeJSON(w, map[string]string{"jid": jid.String(), "tag": req.Tag, "result": errText(err)})
	})

	http.HandleFunc("/api/group-settings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID           string  `json:"jid"`
			MemberAddMode *string `json:"member_add_mode"`
			JoinApproval  *bool   `json:"join_approval"`
			Announce      *bool   `json:"announce"`
			Locked        *bool   `json:"locked"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		if req.MemberAddMode != nil && *req.MemberAddMode != string(types.GroupMemberAddModeAdmin) &&
			*req.MemberAddMode != string(types.GroupMemberAddModeAllMember) {
			http.Error(w, "member_add_mode must be admin_add or all_member_add", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		applied := map[string]string{}
		if req.MemberAddMode != nil {
			applied["member_add_mode"] = errText(client.SetGroupMemberAddMode(ctx, jid, types.GroupMemberAddMode(*req.MemberAddMode)))
		}
		if req.JoinApproval != nil {
			applied["join_approval"] = errText(client.SetGroupJoinApprovalMode(ctx, jid, *req.JoinApproval))
		}
		if req.Announce != nil {
			applied["announce"] = errText(client.SetGroupAnnounce(ctx, jid, *req.Announce))
		}
		if req.Locked != nil {
			applied["locked"] = errText(client.SetGroupLocked(ctx, jid, *req.Locked))
		}
		if len(applied) == 0 {
			http.Error(w, "no setting given", http.StatusBadRequest)
			return
		}
		for _, result := range applied {
			if result != "ok" {
				w.WriteHeader(http.StatusBadGateway)
				break
			}
		}
		writeJSON(w, map[string]any{"jid": jid.String(), "applied": applied})
	})

	// Adds one person; when their privacy settings refuse direct adds (403), sends them WhatsApp's
	// native group invite card with the server-issued add-request code, as the phone app does.
	http.HandleFunc("/api/group-add-or-invite", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JID   string `json:"jid"`
			Phone string `json:"phone"`
		}
		jid, ok := decodeGroupRequest(w, r, &req, func() string { return req.JID })
		if !ok {
			return
		}
		if !isDigits(req.Phone) {
			http.Error(w, "phone must be digits only with country code", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		target := preferLID(ctx, client, types.NewJID(req.Phone, types.DefaultUserServer))
		res, err := client.UpdateGroupParticipants(ctx, jid, []types.JID{target}, whatsmeow.ParticipantChangeAdd)
		if err != nil || len(res) != 1 {
			http.Error(w, "add failed: "+errText(err), http.StatusBadGateway)
			return
		}
		item := res[0]
		out := map[string]any{"jid": jid.String(), "phone": req.Phone, "recipient": target.String(), "add_error": item.Error}
		if item.Error == 0 {
			out["result"] = "added"
			writeJSON(w, out)
			return
		}
		if item.Error == http.StatusConflict {
			out["result"] = "already_member"
			writeJSON(w, out)
			return
		}
		if item.AddRequest == nil || item.AddRequest.Code == "" {
			w.WriteHeader(http.StatusBadGateway)
			out["result"] = "add refused without invite code"
			writeJSON(w, out)
			return
		}
		info, err := client.GetGroupInfo(ctx, jid)
		if err != nil {
			http.Error(w, "GetGroupInfo failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		msg := &waE2E.Message{GroupInviteMessage: &waE2E.GroupInviteMessage{
			GroupJID:         proto.String(jid.String()),
			InviteCode:       proto.String(item.AddRequest.Code),
			InviteExpiration: proto.Int64(item.AddRequest.Expiration.Unix()),
			GroupName:        proto.String(info.Name),
		}}
		if info.IsParent {
			msg.GroupInviteMessage.GroupType = waE2E.GroupInviteMessage_PARENT.Enum()
		}
		// The send must not die with the HTTP request: a cancelled wait for the server ack would
		// report failure for an invite that already left, and a retry would send a second one.
		sendCtx, sendCancel := context.WithTimeout(context.WithoutCancel(r.Context()), inviteSendTimeout)
		defer sendCancel()
		sent, err := client.SendMessage(sendCtx, target, msg)
		out["message_id"] = sent.ID
		out["invite_expiration"] = item.AddRequest.Expiration.Format(time.RFC3339)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			w.WriteHeader(http.StatusAccepted)
			out["result"] = "invite_maybe_sent: check the chat before any retry"
			writeJSON(w, out)
			return
		}
		if err != nil {
			http.Error(w, "invite send failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		out["result"] = "invite_sent"
		writeJSON(w, out)
	})

	// Read-only: which joined groups contain two or more of the given phones (one IQ for all groups).
	http.HandleFunc("/api/groups-overlap", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Phones []string `json:"phones"`
		}
		if _, ok := decodeGroupRequest(w, r, &req, func() string { return types.GroupServerJID.String() }); !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		wanted := map[string]string{} // LID user or phone -> phone
		for _, phone := range req.Phones {
			if !isDigits(phone) {
				http.Error(w, "phones must be digits only with country code: "+phone, http.StatusBadRequest)
				return
			}
			wanted[phone] = phone
			if lid := preferLID(ctx, client, types.NewJID(phone, types.DefaultUserServer)); lid.Server == types.HiddenUserServer {
				wanted[lid.User] = phone
			}
		}
		groups, err := client.GetJoinedGroups(ctx)
		if err != nil {
			http.Error(w, "GetJoinedGroups failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		type overlap struct {
			JID    string   `json:"jid"`
			Name   string   `json:"name"`
			Size   int      `json:"size"`
			Phones []string `json:"phones"`
		}
		out := []overlap{}
		for _, g := range groups {
			hit := map[string]bool{}
			for _, p := range g.Participants {
				for _, key := range []string{p.JID.User, p.PhoneNumber.User, p.LID.User} {
					if phone, ok := wanted[key]; ok && key != "" {
						hit[phone] = true
					}
				}
			}
			if len(hit) >= 2 {
				o := overlap{JID: g.JID.String(), Name: g.Name, Size: len(g.Participants)}
				for phone := range hit {
					o.Phones = append(o.Phones, phone)
				}
				out = append(out, o)
			}
		}
		writeJSON(w, map[string]any{"groups_checked": len(groups), "overlaps": out})
	})

	// Creates an empty sub-group inside a community (only the bridge account as member).
	// hidden=true sends <hidden_group/>: the group is listed only to its members and community
	// admins. Visibility is fixed at creation and cannot be changed later.
	http.HandleFunc("/api/group-create-sub", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Parent string `json:"jid"`
			Name   string `json:"name"`
			Hidden bool   `json:"hidden"`
		}
		parent, ok := decodeGroupRequest(w, r, &req, func() string { return req.Parent })
		if !ok {
			return
		}
		if n := utf8.RuneCountInString(req.Name); n < 1 || n > maxGroupNameRunes {
			http.Error(w, fmt.Sprintf("name must have 1-%d characters", maxGroupNameRunes), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		children := []waBinary.Node{
			{Tag: "member_add_mode", Content: string(types.GroupMemberAddModeAdmin)},
			{Tag: "ephemeral", Attrs: waBinary.Attrs{"expiration": 0}},
			{Tag: "membership_approval_mode", Content: []waBinary.Node{{
				Tag: "group_join", Attrs: waBinary.Attrs{"state": "on"},
			}}},
			{Tag: "linked_parent", Attrs: waBinary.Attrs{"jid": parent}},
		}
		if req.Hidden {
			children = append(children, waBinary.Node{Tag: "hidden_group"})
		}
		resp, err := client.DangerousInternals().SendIQ(ctx, whatsmeow.DangerousInfoQuery{
			Namespace: "w:g2",
			Type:      "set",
			To:        types.GroupServerJID,
			Content: []waBinary.Node{{
				Tag:     "create",
				Attrs:   waBinary.Attrs{"subject": req.Name},
				Content: children,
			}},
		})
		if err != nil {
			http.Error(w, "create sub-group failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		groupNode, ok := resp.GetOptionalChildByTag("group")
		if !ok {
			http.Error(w, "response has no group node", http.StatusBadGateway)
			return
		}
		id := groupNode.AttrGetter().OptionalString("id")
		if id == "" {
			http.Error(w, "response group node has no id", http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{
			"jid":    types.NewJID(id, types.GroupServer).String(),
			"parent": parent.String(),
			"name":   req.Name,
			"hidden": req.Hidden,
		})
	})
}

// inviteSendTimeout bounds the wait for the server ack of an invite card, independent of the HTTP request.
const inviteSendTimeout = 45 * time.Second

// maxGroupNameRunes is WhatsApp's group subject limit; longer names fail with 406.
const maxGroupNameRunes = 25

// maxParticipantChanges caps one participants call so a single request cannot mass-remove a group.
const maxParticipantChanges = 50

var allowedToggleTags = map[string]bool{
	"allow_non_admin_sub_group_creation":     true,
	"not_allow_non_admin_sub_group_creation": true,
}

// adminView shows what the server reveals about each admin to this account.
type adminView struct {
	JID          string `json:"jid"`
	PhoneNumber  string `json:"phone_number,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
	IsSuperAdmin bool   `json:"is_super_admin"`
}

type rawChild struct {
	Tag     string            `json:"tag"`
	Attrs   map[string]string `json:"attrs,omitempty"`
	Content string            `json:"content,omitempty"`
}

type groupMetaResult struct {
	JID                    string      `json:"jid"`
	Name                   string      `json:"name"`
	IsParent               bool        `json:"is_parent"`
	IsDefaultSubGroup      bool        `json:"is_default_sub_group"`
	LinkedParent           string      `json:"linked_parent,omitempty"`
	IsAnnounce             bool        `json:"is_announce"`
	IsLocked               bool        `json:"is_locked"`
	IsIncognito            bool        `json:"is_incognito"`
	IsJoinApprovalRequired bool        `json:"is_join_approval_required"`
	DefaultApprovalMode    string      `json:"default_membership_approval_mode,omitempty"`
	MemberAddMode          string      `json:"member_add_mode,omitempty"`
	AddressingMode         string      `json:"addressing_mode"`
	ServerSize             int         `json:"server_size"`
	ParticipantsReturned   int         `json:"participants_returned"`
	ParticipantsWithPN     int         `json:"participants_with_pn_in_metadata"`
	ParticipantsWithMask   int         `json:"participants_with_masked_display_name"`
	Admins                 []adminView `json:"admins"`
	ParticipantPNs         []string    `json:"participant_pns"`
	GroupAttrs             []string    `json:"group_attrs"`
	OtherChildren          []rawChild  `json:"other_children"`
}

// fetchGroupMeta sends the same query GetGroupInfo sends, but keeps the raw node so settings
// whatsmeow does not model yet stay visible.
func fetchGroupMeta(ctx context.Context, client *whatsmeow.Client, jid types.JID) (*groupMetaResult, error) {
	resp, err := client.DangerousInternals().SendIQ(ctx, whatsmeow.DangerousInfoQuery{
		Namespace: "w:g2",
		Type:      "get",
		To:        jid,
		Content:   []waBinary.Node{{Tag: "query", Attrs: waBinary.Attrs{"request": "interactive"}}},
	})
	if err != nil {
		return nil, fmt.Errorf("group query failed: %w", err)
	}
	node, ok := resp.GetOptionalChildByTag("group")
	if !ok {
		return nil, errors.New("response has no group node")
	}
	info, err := client.GetGroupInfo(ctx, jid)
	if err != nil {
		return nil, fmt.Errorf("GetGroupInfo failed: %w", err)
	}
	meta := &groupMetaResult{
		JID:                    jid.String(),
		Name:                   info.Name,
		IsParent:               info.IsParent,
		IsDefaultSubGroup:      info.IsDefaultSubGroup,
		IsAnnounce:             info.IsAnnounce,
		IsLocked:               info.IsLocked,
		IsIncognito:            info.IsIncognito,
		IsJoinApprovalRequired: info.IsJoinApprovalRequired,
		DefaultApprovalMode:    info.DefaultMembershipApprovalMode,
		MemberAddMode:          string(info.MemberAddMode),
		AddressingMode:         string(info.AddressingMode),
		ServerSize:             info.ParticipantCount,
		ParticipantsReturned:   len(info.Participants),
	}
	if !info.LinkedParentJID.IsEmpty() {
		meta.LinkedParent = info.LinkedParentJID.String()
	}
	for _, p := range info.Participants {
		if !p.PhoneNumber.IsEmpty() {
			meta.ParticipantsWithPN++
		}
		if p.DisplayName != "" {
			meta.ParticipantsWithMask++
		}
		meta.ParticipantPNs = append(meta.ParticipantPNs, cmpOr(p.PhoneNumber.User, p.JID.String()))
		if p.IsAdmin || p.IsSuperAdmin {
			meta.Admins = append(meta.Admins, adminView{
				JID: p.JID.String(), PhoneNumber: p.PhoneNumber.String(),
				DisplayName: p.DisplayName, IsSuperAdmin: p.IsSuperAdmin,
			})
		}
	}
	for key, val := range node.Attrs {
		meta.GroupAttrs = append(meta.GroupAttrs, fmt.Sprintf("%s=%v", key, val))
	}
	for _, child := range node.GetChildren() {
		if child.Tag == "participant" {
			continue
		}
		rc := rawChild{Tag: child.Tag, Attrs: map[string]string{}}
		for key, val := range child.Attrs {
			rc.Attrs[key] = fmt.Sprint(val)
		}
		if b, isBytes := child.Content.([]byte); isBytes && len(b) < 200 {
			rc.Content = string(b)
		}
		for _, sub := range child.GetChildren() {
			rc.Content += "<" + sub.Tag + fmt.Sprint(sub.Attrs) + ">"
		}
		meta.OtherChildren = append(meta.OtherChildren, rc)
	}
	return meta, nil
}

// decodeGroupRequest decodes a POST JSON body into req and validates the group JID it carries.
func decodeGroupRequest(w http.ResponseWriter, r *http.Request, req any, jidOf func() string) (types.JID, bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return types.JID{}, false
	}
	// Browser pages can POST text/plain to localhost; the Host and JSON checks stop CSRF and DNS rebinding.
	if !isLocalHost(r.Host) {
		http.Error(w, "Forbidden host", http.StatusForbidden)
		return types.JID{}, false
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return types.JID{}, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody)).Decode(req); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return types.JID{}, false
	}
	jid, err := types.ParseJID(jidOf())
	if err != nil || jid.Server != types.GroupServer {
		http.Error(w, "jid must be a group JID (...@g.us)", http.StatusBadRequest)
		return types.JID{}, false
	}
	return jid, true
}

func parseParticipantAction(action string) (whatsmeow.ParticipantChange, error) {
	switch whatsmeow.ParticipantChange(action) {
	case whatsmeow.ParticipantChangeAdd, whatsmeow.ParticipantChangePromote,
		whatsmeow.ParticipantChangeDemote, whatsmeow.ParticipantChangeRemove:
		return whatsmeow.ParticipantChange(action), nil
	}
	return "", fmt.Errorf("unknown action %q", action)
}

// preferLID maps a phone JID to its LID when the store knows it. LID-addressed groups reject
// phone JIDs with 400 bad-request; whatsmeow attaches the phone number to a LID add itself.
func preferLID(ctx context.Context, client *whatsmeow.Client, pn types.JID) types.JID {
	lid, err := client.Store.LIDs.GetLIDForPN(ctx, pn)
	if err != nil {
		client.Log.Warnf("LID lookup for %s failed, using phone JID: %v", pn, err)
		return pn
	}
	if lid.IsEmpty() {
		return pn
	}
	return lid
}

func isDigits(s string) bool {
	if len(s) < 8 || len(s) > 15 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func errText(err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return "ok"
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
