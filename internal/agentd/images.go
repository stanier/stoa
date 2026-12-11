package agentd

import (
	"context"
	"time"

	"github.com/stanier/stoa/internal/artifacts"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/logging"
)

// maxRestoredImage caps an image read back from the attachment store.
const maxRestoredImage = 20 << 20

// resolveSessionImages fills in images that were restored from Postgres as
// attachment references without their bytes. It runs before a turn's first
// model call rather than at load, so restoring sessions at startup reads
// nothing from S3. An image that can no longer be read becomes a note in the
// message text, so the model knows it was there.
func (s *Server) resolveSessionImages(ctx context.Context, sess *Session) {
	sess.mu.Lock()
	type pending struct {
		idx     int
		content string
	}
	var todo []pending
	var cp []chat.Message
	for i, m := range sess.messages {
		for _, ip := range m.ImageParts {
			if ip.URL == "" {
				todo = append(todo, pending{idx: i, content: m.Content})
				mc := m
				mc.ImageParts = append([]chat.ImagePart(nil), m.ImageParts...)
				cp = append(cp, mc)
				break
			}
		}
	}
	sess.mu.Unlock()
	if len(todo) == 0 {
		return
	}

	var resolve chat.ImageResolver
	if s.attachments != nil {
		resolve = func(id, mime string) (string, error) {
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			data, err := s.attachments.Get(rctx, id, maxRestoredImage)
			if err != nil {
				return "", err
			}
			if mime == "" {
				mime = "image/png"
			}
			return artifacts.DataURI(mime, data), nil
		}
	}
	if missing := chat.ResolveImageParts(cp, resolve); missing > 0 {
		logging.Infof("agentd: %d restored image(s) unavailable (session %s)", missing, sess.id)
	}

	// Apply only where the message is still the one we copied (compaction
	// may have replaced the history meanwhile).
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for k, p := range todo {
		if p.idx < len(sess.messages) && sess.messages[p.idx].Content == p.content {
			sess.messages[p.idx].ImageParts = cp[k].ImageParts
			sess.messages[p.idx].Content = cp[k].Content
		}
	}
}
