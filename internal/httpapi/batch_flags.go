package httpapi

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/nil-err/letterroost/internal/db"
)

const maxBatchFlagMessages = 200

func (s *Server) handleBatchFlags(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MessageIDs []string `json:"message_ids"`
		updateFlagsRequest
		Collect *bool `json:"collect"`
	}
	if !strictJSON(w, r, &req) {
		return
	}
	ids := cleanTrimmedList(req.MessageIDs)
	switch {
	case len(ids) == 0:
		writeError(w, 400, "message_ids must not be empty")
		return
	case len(ids) > maxBatchFlagMessages:
		writeError(w, 400, "too many message_ids (max 200)")
		return
	case req.IsRead == nil && req.IsStarred == nil && req.Collect == nil:
		writeError(w, 400, "at least one of is_read or is_starred is required")
		return
	}
	ctx := r.Context()
	updated := []string{}
	failed := []map[string]string{}
	fail := func(id, msg string) { failed = append(failed, map[string]string{"id": id, "error": msg}) }
	// Collect owns verified filesystem copies and its own transactions.
	if req.Collect != nil {
		ready := []string{}
		for _, id := range ids {
			var err error
			if *req.Collect {
				// A repeated request must not replace existing notes or emit a second event.
				folders, e := db.ListFoldersForMessage(ctx, s.store.DB(), id)
				err = e
				exists := false
				for _, folder := range folders {
					if folder.Path == "Collect" {
						exists = true
						break
					}
				}
				if err == nil && !exists {
					_, err = s.archive.CopyToFolder(ctx, id, "Collect", "")
				}
			} else {
				if _, err = db.GetMessageByID(ctx, s.store.DB(), id); err == nil {
					err = s.archive.RemoveFromFolder(ctx, id, "Collect")
					if errors.Is(err, db.ErrNotFound) {
						err = nil
					}
				}
			}
			if errors.Is(err, db.ErrNotFound) {
				fail(id, "message not found")
			} else if err != nil {
				fail(id, "failed to update collection")
			} else {
				ready = append(ready, id)
			}
		}
		ids = ready
	}
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.live(tx, current(r)); err != nil {
			return err
		}
		for _, id := range ids {
			msg, err := db.GetMessageByID(ctx, tx, id)
			if errors.Is(err, db.ErrNotFound) {
				fail(id, "message not found")
				continue
			}
			if err != nil {
				return err
			}
			if req.IsRead != nil {
				msg.IsRead = *req.IsRead
			}
			if req.IsStarred != nil {
				msg.IsStarred = *req.IsStarred
			}
			if req.IsRead != nil || req.IsStarred != nil {
				if err = db.UpdateMessageFlags(ctx, tx, id, msg.IsRead, msg.IsStarred); err != nil {
					return err
				}
			}
			updated = append(updated, id)
		}
		return nil
	})
	if err != nil {
		writeError(w, 500, "failed to update flags")
		return
	}
	writeJSON(w, 200, map[string]any{"updated": updated, "failed": failed})
}
