package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	groupRequestTimeout = 30 * time.Second
	maxGroupPhotoBytes  = 5 << 20
)

// registerGroupHandlers adds group endpoints to the REST API:
//
//	GET  /api/groups             joined groups (JID + name), live from WhatsApp, not from the message DB
//	POST /api/group-info         {"jid": "...@g.us"} -> name, topic, participants with phone (metadata or LID map) and stored names (read-only)
//	POST /api/group-picture      {"jid": "...@g.us"} -> current picture URL (read-only)
//	POST /api/set-group-photo    {"jid": "...@g.us", "image_path": "/abs/file.jpg"} -> new picture ID
func registerGroupHandlers(client *whatsmeow.Client) {
	http.HandleFunc("/api/groups", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		groups, err := client.GetJoinedGroups(ctx)
		if err != nil {
			http.Error(w, "GetJoinedGroups failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		type groupResult struct {
			JID  string `json:"jid"`
			Name string `json:"name"`
		}
		results := make([]groupResult, 0, len(groups))
		for _, g := range groups {
			results = append(results, groupResult{JID: g.JID.String(), Name: g.Name})
		}
		writeJSON(w, results)
	})

	http.HandleFunc("/api/group-info", func(w http.ResponseWriter, r *http.Request) {
		jid, ok := decodeGroupJID(w, r, nil)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		info, err := client.GetGroupInfo(ctx, jid)
		if err != nil {
			http.Error(w, "GetGroupInfo failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, buildGroupInfoResult(ctx, client, info))
	})

	http.HandleFunc("/api/group-picture", func(w http.ResponseWriter, r *http.Request) {
		jid, ok := decodeGroupJID(w, r, nil)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		info, err := client.GetProfilePictureInfo(ctx, jid, &whatsmeow.GetProfilePictureParams{})
		if err != nil {
			http.Error(w, "GetProfilePictureInfo failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		if info == nil {
			http.Error(w, "group has no picture", http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]string{"jid": jid.String(), "url": info.URL, "id": info.ID, "type": info.Type})
	})

	http.HandleFunc("/api/set-group-photo", func(w http.ResponseWriter, r *http.Request) {
		var imagePath string
		jid, ok := decodeGroupJID(w, r, &imagePath)
		if !ok {
			return
		}
		if imagePath == "" {
			http.Error(w, "image_path is required", http.StatusBadRequest)
			return
		}
		data, err := os.ReadFile(imagePath)
		if err != nil {
			http.Error(w, "cannot read image: "+err.Error(), http.StatusBadRequest)
			return
		}
		if len(data) == 0 || len(data) > maxGroupPhotoBytes {
			http.Error(w, "image must be a non-empty JPEG up to 5 MB", http.StatusBadRequest)
			return
		}
		if http.DetectContentType(data) != "image/jpeg" {
			http.Error(w, "image must be JPEG", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
		defer cancel()
		pictureID, err := client.SetGroupPhoto(ctx, jid, data)
		if err != nil {
			http.Error(w, "SetGroupPhoto failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]string{"jid": jid.String(), "picture_id": pictureID})
	})
}

type groupParticipantResult struct {
	JID          string `json:"jid"`
	Phone        string `json:"phone"`
	PhoneSource  string `json:"phone_source"`
	LID          string `json:"lid"`
	IsAdmin      bool   `json:"is_admin"`
	IsSuperAdmin bool   `json:"is_super_admin"`
	DisplayName  string `json:"display_name,omitempty"`
	FullName     string `json:"full_name,omitempty"`
	PushName     string `json:"push_name,omitempty"`
	BusinessName string `json:"business_name,omitempty"`
}

type groupInfoResult struct {
	JID             string                   `json:"jid"`
	Name            string                   `json:"name"`
	Topic           string                   `json:"topic,omitempty"`
	Owner           string                   `json:"owner,omitempty"`
	Created         time.Time                `json:"created"`
	AddressingMode  string                   `json:"addressing_mode"`
	ParticipantsCnt int                      `json:"participant_count"`
	Participants    []groupParticipantResult `json:"participants"`
}

// buildGroupInfoResult is read-only: one GetGroupInfo call upstream, everything else from the local store.
func buildGroupInfoResult(ctx context.Context, client *whatsmeow.Client, info *types.GroupInfo) groupInfoResult {
	res := groupInfoResult{
		JID:             info.JID.String(),
		Name:            info.Name,
		Topic:           info.Topic,
		Owner:           info.OwnerJID.String(),
		Created:         info.GroupCreated,
		AddressingMode:  string(info.AddressingMode),
		ParticipantsCnt: len(info.Participants),
		Participants:    make([]groupParticipantResult, 0, len(info.Participants)),
	}
	for _, p := range info.Participants {
		res.Participants = append(res.Participants, resolveParticipant(ctx, client, p))
	}
	return res
}

func resolveParticipant(ctx context.Context, client *whatsmeow.Client, p types.GroupParticipant) groupParticipantResult {
	out := groupParticipantResult{
		JID:          p.JID.ToNonAD().String(),
		IsAdmin:      p.IsAdmin,
		IsSuperAdmin: p.IsSuperAdmin,
		DisplayName:  p.DisplayName,
	}
	lid := p.LID
	if lid.IsEmpty() && p.JID.Server == types.HiddenUserServer {
		lid = p.JID
	}
	if !lid.IsEmpty() {
		out.LID = lid.ToNonAD().String()
	}

	var pn types.JID
	switch {
	case !p.PhoneNumber.IsEmpty() && p.PhoneNumber.Server == types.DefaultUserServer:
		pn, out.PhoneSource = p.PhoneNumber.ToNonAD(), "group_metadata"
	case p.JID.Server == types.DefaultUserServer:
		pn, out.PhoneSource = p.JID.ToNonAD(), "participant_jid"
	case !lid.IsEmpty():
		if mapped, err := client.Store.LIDs.GetPNForLID(ctx, lid.ToNonAD()); err == nil && !mapped.IsEmpty() {
			pn, out.PhoneSource = mapped.ToNonAD(), "lid_map"
		}
	}
	if !pn.IsEmpty() {
		out.Phone = pn.User
	}

	for _, candidate := range []types.JID{pn, lid} {
		if candidate.IsEmpty() {
			continue
		}
		c, err := client.Store.Contacts.GetContact(ctx, candidate.ToNonAD())
		if err != nil || !c.Found {
			continue
		}
		if out.FullName == "" {
			out.FullName = c.FullName
		}
		if out.PushName == "" {
			out.PushName = c.PushName
		}
		if out.BusinessName == "" {
			out.BusinessName = c.BusinessName
		}
	}
	return out
}

// decodeGroupJID reads {"jid": ..., "image_path": ...} from a POST body and validates the group JID.
func decodeGroupJID(w http.ResponseWriter, r *http.Request, imagePath *string) (types.JID, bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return types.JID{}, false
	}
	var req struct {
		JID       string `json:"jid"`
		ImagePath string `json:"image_path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return types.JID{}, false
	}
	jid, err := types.ParseJID(req.JID)
	if err != nil || jid.Server != types.GroupServer {
		http.Error(w, "jid must be a group JID (...@g.us)", http.StatusBadRequest)
		return types.JID{}, false
	}
	if imagePath != nil {
		*imagePath = req.ImagePath
	}
	return jid, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, "encode failed: "+err.Error(), http.StatusInternalServerError)
	}
}
