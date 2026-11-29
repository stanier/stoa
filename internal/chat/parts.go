package chat

import (
	"fmt"
	"strings"
)

// Part types stored with a message.
const (
	PartImage = "image"
	PartAudio = "audio"
)

// MessagePart is the persisted form of a message's non-text content. Images
// are kept as references (an upload's attachment ID or an https URL), never
// as inline base64; audio is kept as its transcript only.
type MessagePart struct {
	Type         string  `json:"type"`
	AttachmentID string  `json:"attachment_id,omitempty"`
	URL          string  `json:"url,omitempty"` // https URLs only
	Name         string  `json:"name,omitempty"`
	MimeType     string  `json:"mime_type,omitempty"`
	Detail       string  `json:"detail,omitempty"`
	Seconds      float64 `json:"seconds,omitempty"`
	Transcript   string  `json:"transcript,omitempty"`
}

// PartsForStorage returns the parts of m to persist beside its text.
func PartsForStorage(m Message) []MessagePart {
	var parts []MessagePart
	for _, ip := range m.ImageParts {
		p := MessagePart{
			Type:         PartImage,
			AttachmentID: ip.AttachmentID,
			Name:         ip.Name,
			MimeType:     ip.MimeType,
			Detail:       ip.Detail,
		}
		if strings.HasPrefix(ip.URL, "https://") {
			p.URL = ip.URL
		}
		parts = append(parts, p)
	}
	for _, t := range m.Transcripts {
		parts = append(parts, MessagePart{
			Type:       PartAudio,
			Name:       t.Name,
			MimeType:   t.MimeType,
			Seconds:    t.Seconds,
			Transcript: t.Transcript,
		})
	}
	return parts
}

// ApplyStoredParts puts persisted parts back on m. Image parts come back with
// their reference but no data; callers resolve AttachmentID before sending
// the message to a model (see ResolveImageParts).
func ApplyStoredParts(m *Message, parts []MessagePart) {
	for _, p := range parts {
		switch p.Type {
		case PartImage:
			m.ImageParts = append(m.ImageParts, ImagePart{
				URL:          p.URL,
				Detail:       p.Detail,
				AttachmentID: p.AttachmentID,
				Name:         p.Name,
				MimeType:     p.MimeType,
			})
		case PartAudio:
			m.Transcripts = append(m.Transcripts, AudioTranscript{
				Name:       p.Name,
				MimeType:   p.MimeType,
				Seconds:    p.Seconds,
				Transcript: p.Transcript,
			})
		}
	}
}

// ImageResolver fetches an uploaded image by attachment ID and returns a
// data: URI for it.
type ImageResolver func(attachmentID, mimeType string) (string, error)

// ResolveImageParts fills in the data of image parts that only carry a
// reference. An image that cannot be resolved (no resolver, the upload is
// gone, or it was never kept) is replaced by a short text note, so the
// conversation still reads correctly. It returns how many were replaced.
func ResolveImageParts(msgs []Message, resolve ImageResolver) int {
	missing := 0
	for i := range msgs {
		m := &msgs[i]
		if len(m.ImageParts) == 0 {
			continue
		}
		kept := make([]ImagePart, 0, len(m.ImageParts)) // fresh slice: callers may share the old one
		var notes []string
		for _, ip := range m.ImageParts {
			if ip.URL != "" {
				kept = append(kept, ip)
				continue
			}
			if ip.AttachmentID != "" && resolve != nil {
				if uri, err := resolve(ip.AttachmentID, ip.MimeType); err == nil && uri != "" {
					ip.URL = uri
					kept = append(kept, ip)
					continue
				}
			}
			missing++
			notes = append(notes, imageNote(ip))
		}
		if len(kept) == 0 {
			m.ImageParts = nil
		} else {
			m.ImageParts = kept
		}
		if len(notes) > 0 {
			note := strings.Join(notes, "\n")
			if m.Content != "" {
				m.Content = note + "\n\n" + m.Content
			} else {
				m.Content = note
			}
		}
	}
	return missing
}

func imageNote(ip ImagePart) string {
	name := ip.Name
	if name == "" {
		name = "image"
	}
	if ip.AttachmentID != "" {
		return fmt.Sprintf("[Image %s is no longer available to view; attachment_id=%s]", name, ip.AttachmentID)
	}
	return fmt.Sprintf("[Image %s was not kept]", name)
}
