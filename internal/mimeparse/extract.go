package mimeparse

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/emersion/go-message"
)

// ErrPartNotFound is returned when the requested MIME part_id does not exist in the .eml message.
var ErrPartNotFound = errors.New("mime part not found")

// ExtractPart streams the decoded body of the exact MIME part matching targetPartID
// from an RFC 5322 stream directly into dst without buffering large attachments in RAM.
func ExtractPart(r io.Reader, targetPartID string, dst io.Writer) (*AttachmentMeta, error) {
	targetPartID = strings.TrimSpace(targetPartID)
	if targetPartID == "" {
		return nil, ErrPartNotFound
	}
	if r == nil || dst == nil {
		return nil, errors.New("reader and writer are required")
	}

	entity, err := message.Read(r)
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, fmt.Errorf("read mime message: %w", err)
	}
	if entity == nil {
		return nil, ErrPartNotFound
	}

	var found *AttachmentMeta
	var extractErr error
	extractWalk(entity, "1", targetPartID, dst, &found, &extractErr, 0)
	if extractErr != nil {
		return nil, extractErr
	}
	if found == nil {
		return nil, ErrPartNotFound
	}
	return found, nil
}

func extractWalk(e *message.Entity, partID, targetPartID string, dst io.Writer, found **AttachmentMeta, extractErr *error, depth int) {
	if e == nil || *found != nil || *extractErr != nil || depth > maxMIMEWalkDepth {
		return
	}

	mediaType, params, err := e.Header.ContentType()
	if err != nil {
		mediaType = "text/plain"
		params = nil
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		mediaType = "text/plain"
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		mr := e.MultipartReader()
		if mr == nil {
			return
		}
		idx := 0
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			idx++
			childID := fmt.Sprintf("%s.%d", partID, idx)
			if err != nil && !message.IsUnknownCharset(err) {
				break
			}
			if part != nil {
				extractWalk(part, childID, targetPartID, dst, found, extractErr, depth+1)
				if *found != nil || *extractErr != nil {
					return
				}
			}
		}
		return
	}

	if partID != targetPartID {
		_, _ = io.Copy(io.Discard, e.Body)
		return
	}

	disp, dispParams, _ := e.Header.ContentDisposition()
	disp = strings.ToLower(strings.TrimSpace(disp))
	noopWarn := func(string) {}
	filename := ""
	if dispParams != nil {
		filename = decodeHeaderValue(dispParams["filename"], noopWarn)
	}
	if filename == "" && params != nil {
		filename = decodeHeaderValue(params["name"], noopWarn)
	}
	contentID := strings.Trim(strings.TrimSpace(e.Header.Get("Content-ID")), "<>")
	isInline := disp == "inline" || (contentID != "" && disp != "attachment")

	n, err := io.Copy(dst, e.Body)
	if err != nil {
		*extractErr = fmt.Errorf("stream attachment %s: %w", partID, err)
		return
	}
	*found = &AttachmentMeta{
		PartID:      partID,
		Filename:    filename,
		ContentType: mediaType,
		Size:        n,
		ContentID:   contentID,
		IsInline:    isInline && disp != "attachment",
	}
}
