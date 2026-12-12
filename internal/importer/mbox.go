package importer

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
)

// MboxReader streams individual RFC 5322 messages out of an RFC 4155 / Thunderbird mbox file
// with O(1) memory per message (suitable for multi-tens-of-MB attachments without OOM).
type MboxReader struct {
	br                  *bufio.Reader
	pendingLine         []byte
	pendingLineIsPrefix bool
	eof                 bool
	curMsg              *mboxMessageReader
}

// NewMboxReader constructs a streaming mbox reader over r.
func NewMboxReader(r io.Reader) *MboxReader {
	return &MboxReader{
		br: bufio.NewReaderSize(r, 64*1024),
	}
}

// NextMessage advances to the next message in the mbox stream and returns an io.Reader for
// its RFC 5322 bytes alongside any envelope timestamp parsed from the "From " line.
// If a file has no leading "From " envelope (including files whose first line exceeds 64 KiB),
// the entire raw stream is returned without truncation.
// Returns io.EOF when no more messages remain.
func (m *MboxReader) NextMessage() (io.Reader, time.Time, error) {
	// Drain any unread bytes from the previous message so stream positioning stays exact.
	if m.curMsg != nil && !m.curMsg.done {
		if _, err := io.Copy(io.Discard, m.curMsg); err != nil {
			return nil, time.Time{}, err
		}
	}

	// Locate the next "From " separator line (or non-envelope raw message start).
	for {
		var line []byte
		var isPrefix bool
		var err error

		if m.pendingLine != nil {
			line = m.pendingLine
			isPrefix = m.pendingLineIsPrefix
			m.pendingLine = nil
			m.pendingLineIsPrefix = false
		} else {
			if m.eof {
				return nil, time.Time{}, io.EOF
			}
			line, err = m.br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				// First line exceeds 64 KiB buffer: cannot be a valid "From " separator (<=512B)
				// or a blank line. Stream this prefix + all remaining bytes verbatim without truncation.
				m.pendingLine = append([]byte(nil), line...)
				m.pendingLineIsPrefix = true
				msg := &mboxMessageReader{parent: m, hasEnvelope: false}
				m.curMsg = msg
				return msg, time.Time{}, nil
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					m.eof = true
					if len(line) == 0 {
						return nil, time.Time{}, io.EOF
					}
				} else {
					return nil, time.Time{}, err
				}
			}
		}

		if !isPrefix {
			if ok, ts := parseFromSeparator(line); ok {
				msg := &mboxMessageReader{parent: m, hasEnvelope: true}
				m.curMsg = msg
				return msg, ts, nil
			}
			// Skip pure blank lines before the first message.
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
		}

		// Non-envelope raw message fallback: preserve the already-read prefix/line intact
		// and stream all remaining bytes of the line and message without dropping anything.
		m.pendingLine = append([]byte(nil), line...)
		m.pendingLineIsPrefix = isPrefix
		msg := &mboxMessageReader{parent: m, hasEnvelope: false}
		m.curMsg = msg
		return msg, time.Time{}, nil
	}
}

type mboxMessageReader struct {
	parent       *MboxReader
	hasEnvelope  bool
	buf          []byte // buffered bytes of the current line chunk ready to serve
	pendingBlank []byte // single blank line held back in case it's the mbox framing delimiter before next "From "
	sawBodySep   bool   // true after at least one blank line (header/body separator) was emitted
	inLongLine   bool   // true when currently streaming continuation chunks of a very long non-From line
	done         bool
}

func (r *mboxMessageReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if len(r.buf) > 0 {
			n := copy(p, r.buf)
			r.buf = r.buf[n:]
			if len(r.buf) == 0 {
				r.buf = nil
			}
			return n, nil
		}
		if r.done {
			return 0, io.EOF
		}

		if r.inLongLine {
			chunk, err := r.parent.br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				r.buf = append([]byte(nil), chunk...)
				continue
			}
			r.inLongLine = false
			if len(chunk) > 0 {
				r.buf = append([]byte(nil), chunk...)
			}
			if err != nil && !errors.Is(err, io.EOF) {
				r.done = true
				return 0, err
			}
			if errors.Is(err, io.EOF) {
				r.parent.eof = true
				if len(r.buf) == 0 {
					r.done = true
					return 0, io.EOF
				}
			}
			continue
		}

		// Read the start of the next line (either from pendingLine or underlying reader).
		var line []byte
		var isPrefix bool
		var err error
		if r.parent.pendingLine != nil {
			line = r.parent.pendingLine
			isPrefix = r.parent.pendingLineIsPrefix
			r.parent.pendingLine = nil
			r.parent.pendingLineIsPrefix = false
		} else {
			if r.parent.eof {
				// At EOF: for standard mbox messages (with envelope), drop one trailing framing
				// blank line inside the body so EOF and mid-file messages match byte-for-byte.
				// For raw non-envelope files, preserve every byte verbatim.
				if len(r.pendingBlank) > 0 && (!r.hasEnvelope || !r.sawBodySep) {
					r.buf = append([]byte(nil), r.pendingBlank...)
					r.pendingBlank = nil
					r.sawBodySep = true
					continue
				}
				r.pendingBlank = nil
				r.done = true
				return 0, io.EOF
			}
			line, err = r.parent.br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				isPrefix = true
				err = nil
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				r.parent.eof = true
				if len(line) == 0 {
					if len(r.pendingBlank) > 0 && (!r.hasEnvelope || !r.sawBodySep) {
						r.buf = append([]byte(nil), r.pendingBlank...)
						r.pendingBlank = nil
						r.sawBodySep = true
						continue
					}
					r.pendingBlank = nil
					r.done = true
					return 0, io.EOF
				}
			} else {
				r.done = true
				return 0, err
			}
		}

		// Check if this line starts the NEXT message ("From <sender> <date>").
		if !isPrefix {
			if ok, _ := parseFromSeparator(line); ok {
				// Stash the "From " line for NextMessage(); discard the single framing blank line before it.
				r.parent.pendingLine = append([]byte(nil), line...)
				r.parent.pendingLineIsPrefix = false
				r.pendingBlank = nil
				r.done = true
				return 0, io.EOF
			}
		}

		// Handle blank line buffering (hold back at most one blank line to inspect the following line).
		if !isPrefix && isBlankLine(line) {
			if len(r.pendingBlank) > 0 {
				// Previous pending blank was part of the message content; emit it and hold the new one.
				r.buf = append([]byte(nil), r.pendingBlank...)
				r.pendingBlank = append(r.pendingBlank[:0], line...)
				r.sawBodySep = true
				continue
			}
			r.pendingBlank = append(r.pendingBlank[:0], line...)
			continue
		}

		// Current line is real content: unescape mboxrd ">+From " for standard mbox messages.
		outLine := line
		if r.hasEnvelope {
			outLine = unescapeFromLine(line)
		}
		if isPrefix {
			r.inLongLine = true
		}

		if len(r.pendingBlank) > 0 {
			combined := make([]byte, 0, len(r.pendingBlank)+len(outLine))
			combined = append(combined, r.pendingBlank...)
			combined = append(combined, outLine...)
			r.buf = combined
			r.pendingBlank = nil
			r.sawBodySep = true
		} else {
			r.buf = append([]byte(nil), outLine...)
		}
	}
}

func isBlankLine(line []byte) bool {
	return bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n"))
}

// unescapeFromLine implements RFC 4155 / mboxrd unescaping: strips one leading '>' from lines matching ^>+From .
func unescapeFromLine(line []byte) []byte {
	i := 0
	for i < len(line) && line[i] == '>' {
		i++
	}
	if i > 0 && len(line)-i >= 5 && bytes.Equal(line[i:i+5], []byte("From ")) {
		return line[1:]
	}
	return line
}

var (
	// Matches RFC 4155 / Thunderbird ctime date tail, e.g.:
	//   "From - Tue Dec  8 07:30:00 2026"
	//   "From user@example.com Mon Jan 02 15:04:05 2024"
	//   "From MAILER-DAEMON Fri Feb 29 12:00:00 +0800 2024"
	fromLineCtimeRegex = regexp.MustCompile(
		`^From \S+\s+(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+\d{1,2}\s+\d{2}:\d{2}:\d{2}(?:\s+[+-]\d{4}|\s+[A-Z]{2,5})?\s+\d{4}(?:\s+[+-]\d{4})?$`,
	)
	// Also accept ISO/RFC3339 timestamps in synthetic/exported mboxes.
	fromLineISORegex = regexp.MustCompile(
		`^From \S+\s+\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})$`,
	)
)

func parseFromSeparator(line []byte) (bool, time.Time) {
	if !bytes.HasPrefix(line, []byte("From ")) {
		return false, time.Time{}
	}
	trimmed := strings.TrimRight(string(line), "\r\n")
	if len(trimmed) > 512 {
		return false, time.Time{}
	}
	if !fromLineCtimeRegex.MatchString(trimmed) && !fromLineISORegex.MatchString(trimmed) {
		return false, time.Time{}
	}

	// Extract date portion after "From <token> ".
	rest := strings.TrimSpace(trimmed[5:])
	sp := strings.IndexAny(rest, " \t")
	if sp < 0 {
		return true, time.Time{}
	}
	dateStr := strings.TrimSpace(rest[sp+1:])

	layouts := []string{
		time.ANSIC,
		"Mon Jan 2 15:04:05 2006",
		"Mon Jan _2 15:04:05 2006 -0700",
		"Mon Jan _2 15:04:05 -0700 2006",
		time.UnixDate,
		time.RubyDate,
		time.RFC3339,
		time.RFC3339Nano,
	}
	for _, l := range layouts {
		if dt, err := time.Parse(l, dateStr); err == nil {
			return true, dt.UTC()
		}
	}
	return true, time.Time{}
}
