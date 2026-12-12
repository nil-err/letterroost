package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

type canonicalDraftAttachment struct {
	ID                 string `json:"id"`
	Filename           string `json:"filename"`
	ContentType        string `json:"content_type"`
	Size               int64  `json:"size"`
	StorageRelPath     string `json:"storage_rel_path"`
	SourceMessageID    string `json:"source_message_id"`
	SourceAttachmentID string `json:"source_attachment_id"`
	ContentSHA256      string `json:"content_sha256,omitempty"`
}

type canonicalDraftSnapshot struct {
	AccountID              string                     `json:"account_id"`
	FromAddress            string                     `json:"from_address"`
	FromName               string                     `json:"from_name"`
	ReplyTo                string                     `json:"reply_to"`
	ToJSON                 string                     `json:"to_json"`
	CCJSON                 string                     `json:"cc_json"`
	BCCJSON                string                     `json:"bcc_json"`
	Subject                string                     `json:"subject"`
	TextBody               string                     `json:"text_body"`
	HTMLBody               string                     `json:"html_body"`
	ReplyToMessageID       string                     `json:"reply_to_message_id"`
	InReplyTo              string                     `json:"in_reply_to"`
	ReferencesJSON         string                     `json:"references_json"`
	ForwardSourceMessageID string                     `json:"forward_source_message_id"`
	Attachments            []canonicalDraftAttachment `json:"attachments"`
}

// ComputeDraftContentDigest calculates a deterministic SHA-256 hex digest over all outbound-significant
// fields and attachments of a draft, binding human approval tokens strictly to the exact reviewed content.
func ComputeDraftContentDigest(d *Draft, atts []*DraftAttachment) string {
	if d == nil {
		return ""
	}
	cAtts := make([]canonicalDraftAttachment, 0, len(atts))
	for _, a := range atts {
		if a == nil {
			continue
		}
		cAtts = append(cAtts, canonicalDraftAttachment{
			ID:                 a.ID,
			Filename:           a.Filename,
			ContentType:        a.ContentType,
			Size:               a.Size,
			StorageRelPath:     a.StorageRelPath,
			SourceMessageID:    a.SourceMessageID,
			SourceAttachmentID: a.SourceAttachmentID,
			ContentSHA256:      a.ContentSHA256,
		})
	}
	sort.Slice(cAtts, func(i, j int) bool {
		if cAtts[i].ID != cAtts[j].ID {
			return cAtts[i].ID < cAtts[j].ID
		}
		return cAtts[i].Filename < cAtts[j].Filename
	})

	snap := canonicalDraftSnapshot{
		AccountID:              d.AccountID,
		FromAddress:            d.FromAddress,
		FromName:               d.FromName,
		ReplyTo:                d.ReplyTo,
		ToJSON:                 d.ToJSON,
		CCJSON:                 d.CCJSON,
		BCCJSON:                d.BCCJSON,
		Subject:                d.Subject,
		TextBody:               d.TextBody,
		HTMLBody:               d.HTMLBody,
		ReplyToMessageID:       d.ReplyToMessageID,
		InReplyTo:              d.InReplyTo,
		ReferencesJSON:         d.ReferencesJSON,
		ForwardSourceMessageID: d.ForwardSourceMessageID,
		Attachments:            cAtts,
	}
	raw, _ := json.Marshal(snap)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
