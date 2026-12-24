package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"takt.now/takt/internal/logtext"
	"takt.now/takt/internal/model"
)

// A panel shows a log a part at a time: its end first, then what came since.
// Each part is bounded and holds whole lines, so that parts put one after the
// other are the log.

// MaxLogPart is the most of a log one part holds.
const MaxLogPart = 64 << 10

// The response headers of a part of a log: where it starts and ends, how long
// the log was then, and the job's state. A coordinator from before parts sends
// the whole log and none of these.
const (
	logOffsetHeader = "X-Takt-Log-Offset"
	logNextHeader   = "X-Takt-Log-Next"
	logSizeHeader   = "X-Takt-Log-Size"
	logStateHeader  = "X-Takt-Log-State"
	// logOpenHeader is how many bytes at the end of the answer are the line
	// the job is in the middle of, for who asked for it (open=1).
	logOpenHeader = "X-Takt-Log-Open"
)

// LogPart is a part of a job's log as text to show (logtext.Clean). The next
// part starts at Next. Size is past Next while there is more, or while the
// job is in the middle of a line.
type LogPart struct {
	ID     string         `json:"id"`
	State  model.JobState `json:"state"`
	Offset int64          `json:"offset"`
	Next   int64          `json:"next"`
	Size   int64          `json:"size"`
	// Truncated says that this is the log's end, and lines before it are
	// left out.
	Truncated bool   `json:"truncated"`
	Text      string `json:"text"`
	// Open is the line the job is in the middle of, as it stands now: a
	// progress bar, a prompt. It is no part of Text or of what Next counts,
	// so the next answer has it again, longer, redrawn or in its Text.
	Open string `json:"open,omitempty"`
}

// shown is p of raw, asked for from offset, as text to show.
func (p LogPart) shown(raw []byte, offset int64) LogPart {
	p.Truncated, p.Text, p.Open = p.Offset > 0 && p.Offset != offset, logtext.Clean(raw), logtext.Clean([]byte(p.Open))
	return p
}

// LogPart is the part of job id's log from offset, or its end when offset is
// negative.
func (c *Coordinator) LogPart(id string, offset int64) (LogPart, error) {
	p, raw, err := c.logPart(id, offset, MaxLogPart)
	return p.shown(raw, offset), err
}

// logPart reads up to limit bytes of job id's log from offset, or its end when
// offset is negative or past the log, which is then another than it was. Open
// is as the job wrote it.
func (c *Coordinator) logPart(id string, offset int64, limit int) (LogPart, []byte, error) {
	// The state before the log, as followLog does: a job that ended has all
	// its output in the file by then.
	j, ok, err := c.store.GetJob(id)
	if err != nil {
		return LogPart{}, nil, err
	}
	if !ok {
		return LogPart{}, nil, &statusError{http.StatusNotFound, "not found"}
	}
	p := LogPart{ID: id, State: j.State}
	f, err := os.Open(j.LogPath)
	if err != nil {
		return p, nil, nil // it has none yet, or no more
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return p, nil, err
	}
	p.Size = fi.Size()
	read := func(from int64, n int) ([]byte, error) {
		buf := make([]byte, min(int64(n), p.Size-from))
		got, err := f.ReadAt(buf, from)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return buf[:got], err
	}
	var raw []byte
	full := false // one line is longer than a part
	if p.Offset = offset; offset < 0 || offset > p.Size {
		p.Offset = max(0, p.Size-int64(limit))
		if p.Offset == 0 {
			raw, err = read(0, limit)
		} else if raw, err = read(p.Offset-1, limit+1); err == nil && len(raw) > 0 {
			// From the start of a line, unless one line is all there is.
			skip := bytes.IndexByte(raw, '\n') + 1
			if skip == 0 || skip == len(raw) {
				full = true
				for skip = 1; skip < min(len(raw), utf8.UTFMax) && !utf8.RuneStart(raw[skip]); skip++ {
				}
			}
			raw = raw[skip:]
			p.Offset += int64(skip) - 1
		}
	} else {
		raw, err = read(offset, limit)
		full = len(raw) == limit
	}
	if err != nil {
		return p, nil, err
	}
	p.Next = p.Offset + int64(len(raw))
	if end := p.Next == p.Size; !end || !j.State.Terminal() {
		whole, drawnOver := wholeLines(raw, full)
		rest := raw[len(whole)+drawnOver:]
		p.Next -= int64(len(rest))
		if raw = whole; end {
			p.Open = string(wholeRunes(rest))
		}
	}
	return p, raw, nil
}

// wholeLines is raw up to its last line end: the line after it is still being
// written, or comes with the next part. With full, one line fills the part and
// more. Of a progress bar, which draws over itself, only the last state is
// left for the next part, and drawnOver is how many bytes nobody will see.
// Any other such line is cut between two characters.
func wholeLines(raw []byte, full bool) (whole []byte, drawnOver int) {
	if i := bytes.LastIndexByte(raw, '\n'); i >= 0 {
		return raw[:i+1], 0
	}
	if !full {
		return nil, 0
	}
	// What \r took the cursor back over, unless nothing was drawn since.
	drawn := bytes.TrimRight(raw, "\r ")
	if i := bytes.LastIndexByte(drawn, '\r'); i >= 0 {
		return nil, i + 1
	}
	return wholeRunes(raw), 0
}

// wholeRunes is raw without the start of a character at its end.
func wholeRunes(raw []byte) []byte {
	for i := len(raw) - 1; i >= max(0, len(raw)-utf8.UTFMax); i-- {
		if utf8.RuneStart(raw[i]) {
			if !utf8.FullRune(raw[i:]) {
				return raw[:i]
			}
			break
		}
	}
	return raw
}

// serveLogPart answers GET /jobs/{id}/logs with tail=N (its last N bytes), or
// with limit=N (N bytes from offset), and says whether it was asked to. With
// open=1 the line the job is in the middle of follows, logOpenHeader long.
func (c *Coordinator) serveLogPart(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	if !q.Has("tail") && !q.Has("limit") {
		return false
	}
	offset, size := int64(-1), q.Get("tail")
	if !q.Has("tail") {
		var err error
		size = q.Get("limit")
		if offset, err = strconv.ParseInt(q.Get("offset"), 10, 64); err != nil || offset < 0 {
			http.Error(w, "bad offset", http.StatusBadRequest)
			return true
		}
	}
	limit, err := strconv.Atoi(size)
	if err != nil || limit <= 0 {
		http.Error(w, "bad log size", http.StatusBadRequest)
		return true
	}
	p, raw, err := c.logPart(r.PathValue("id"), offset, min(limit, MaxLogPart))
	if err != nil {
		writeJSON(w, nil, err)
		return true
	}
	for name, n := range map[string]int64{logOffsetHeader: p.Offset, logNextHeader: p.Next, logSizeHeader: p.Size} {
		w.Header().Set(name, strconv.FormatInt(n, 10))
	}
	if q.Get("open") == "1" {
		w.Header().Set(logOpenHeader, strconv.Itoa(len(p.Open)))
		raw = append(raw, p.Open...)
	}
	w.Header().Set(logStateHeader, string(p.State))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(raw)
	return true
}

// LogPart is Coordinator.LogPart over the client API.
func (c *Client) LogPart(ctx context.Context, id string, offset int64) (LogPart, error) {
	size := strconv.Itoa(MaxLogPart)
	q := url.Values{"tail": {size}}
	if offset >= 0 {
		q = url.Values{"offset": {strconv.FormatInt(offset, 10)}, "limit": {size}}
	}
	q.Set("open", "1")
	req, err := c.newRequest(ctx, "GET", "/jobs/"+url.PathEscape(id)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return LogPart{}, err
	}
	resp, err := c.do(req)
	if err != nil {
		return LogPart{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return LogPart{}, fmt.Errorf("%s", strings.TrimSpace(string(msg)))
	}
	if resp.Header.Get(logNextHeader) == "" {
		return LogPart{}, errors.New("the coordinator runs an older Takt that can't send part of a log; update it, or use takt logs without --json")
	}
	p := LogPart{ID: id, State: model.JobState(resp.Header.Get(logStateHeader))}
	for name, n := range map[string]*int64{logOffsetHeader: &p.Offset, logNextHeader: &p.Next, logSizeHeader: &p.Size} {
		if *n, err = strconv.ParseInt(resp.Header.Get(name), 10, 64); err != nil {
			return LogPart{}, fmt.Errorf("the coordinator sent a bad %s", name)
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxLogPart))
	if err != nil {
		return LogPart{}, err
	}
	// None from a coordinator that doesn't send it.
	if open, err := strconv.Atoi(resp.Header.Get(logOpenHeader)); err == nil && open > 0 && open <= len(raw) {
		p.Open, raw = string(raw[len(raw)-open:]), raw[:len(raw)-open]
	}
	return p.shown(raw, offset), nil
}
