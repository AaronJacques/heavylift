package coord

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// The end of a log comes first, from the start of a line, and what is added
// comes once and whole: nothing twice, nothing left out.
func TestLogPartsMakeTheLog(t *testing.T) {
	c, client, j, add := followTestJob(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	part := func(offset int64) LogPart {
		t.Helper()
		p, err := client.LogPart(ctx, j.ID, offset)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := part(-1); p != (LogPart{ID: j.ID, State: model.StateRunning}) {
		t.Fatalf("an empty log: %+v", p)
	}
	line := strings.Repeat("ü", 49) + "\n" // 99 bytes
	add(strings.Repeat(line, 1000) + "half a l")
	p := part(-1)
	if !p.Truncated || p.Size != 99_008 || p.Next != 99_000 || p.Offset%99 != 0 || p.Offset < p.Size-MaxLogPart || p.Offset > p.Size-MaxLogPart+99 ||
		p.Text != strings.Repeat(line, int(p.Next-p.Offset)/99) {
		t.Fatalf("its end: %+v", p)
	}
	next := p.Next
	if p = part(next); p.Text != "" || p.Next != next || p.Offset != next || p.Truncated {
		t.Fatalf("with half a line since: %+v", p)
	}
	add("ine\n\x1b[32mok\x1b[0m\nmore")
	if p = part(next); p.Text != "half a line\nok\n" || p.Next != p.Size-4 {
		t.Fatalf("what came since: %+v", p)
	}
	next = p.Next
	endJob(t, c, j, model.StateDone, 0)
	if p = part(next); p.Text != "more" || p.State != model.StateDone || p.Next != p.Size {
		t.Fatalf("the job over: %+v", p)
	}

	// From the start, part by part.
	var all strings.Builder
	parts := 0
	for next = 0; ; parts++ {
		p = part(next)
		if p.Offset != next || p.Truncated || p.Next-p.Offset > MaxLogPart {
			t.Fatalf("part %d: %d to %d of %d", parts, p.Offset, p.Next, p.Size)
		}
		if all.WriteString(p.Text); p.Next == p.Size {
			break
		}
		next = p.Next
	}
	if want := strings.Repeat(line, 1000) + "half a line\nok\nmore"; all.String() != want || parts != 1 {
		t.Fatalf("%d parts, %d bytes, want %d", parts+1, all.Len(), len(want))
	}

	// A log shorter than it was is another one.
	if err := os.WriteFile(j.LogPath, []byte("anew\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p = part(next); p.Offset != 0 || p.Text != "anew\n" || p.Truncated {
		t.Fatalf("a new log: %+v", p)
	}
	if _, err := client.LogPart(ctx, "nope", -1); err == nil || err.Error() != "not found" {
		t.Fatalf("no such job: %v", err)
	}
	// The dashboard reads it without the client API.
	if p, err := c.LogPart(j.ID, -1); err != nil || p.Text != "anew\n" || p.Next != 5 {
		t.Fatalf("on the coordinator: %+v %v", p, err)
	}
}

// The line a job is in the middle of shows as it stands, apart from the lines
// that are whole: a progress bar moves, and nothing of it comes twice.
func TestLogPartShowsTheOpenLine(t *testing.T) {
	c, client, j, add := followTestJob(t, "epoch 1\n\x1b[32m10%\r45%")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var text strings.Builder
	next := int64(-1)
	for i, step := range []struct {
		add, text, open string
		over            bool
	}{
		{"", "epoch 1\n", "45%", false},
		{"", "", "45%", false},
		{"\r70%\r", "", "70%", false},     // not drawn again yet
		{"\r90% \xc3", "", "90% ", false}, // half an ü
		{"\xbc", "", "90% ü", false},
		{"\r100%\nepoch 2\n", "100%\nepoch 2\n", "", false},
		{"Continue? \u202e", "", "Continue? ", false},
		{"", "Continue? ", "", true},
	} {
		add(step.add)
		if step.over {
			endJob(t, c, j, model.StateDone, 0)
		}
		here, err := c.LogPart(j.ID, next)
		if err != nil {
			t.Fatal(err)
		}
		p, err := client.LogPart(ctx, j.ID, next)
		if err != nil || p != here {
			t.Fatalf("step %d: the client got %+v (%v), the coordinator %+v", i, p, err, here)
		}
		if p.Text != step.text || p.Open != step.open {
			t.Fatalf("step %d: %q and the open line %q, want %q and %q", i, p.Text, p.Open, step.text, step.open)
		}
		if next >= 0 && p.Offset != next {
			t.Fatalf("step %d: from %d, asked from %d", i, p.Offset, next)
		}
		next = p.Next
		text.WriteString(p.Text)
	}
	if want := "epoch 1\n100%\nepoch 2\nContinue? "; text.String() != want {
		t.Fatalf("all of it: %q, want %q", text.String(), want)
	}
	// Who doesn't ask for the open line gets the whole ones only, as before.
	w := httptest.NewRecorder()
	j.State = model.StateRunning
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.routes().ServeHTTP(w, httptest.NewRequest("GET", "/jobs/"+j.ID+"/logs?offset=0&limit=1000", nil))
	if body := w.Body.String(); !strings.HasSuffix(body, "epoch 2\n") || w.Header().Get(logOpenHeader) != "" {
		t.Fatalf("not asked for it: %q, %v", body, w.Header())
	}
}

// A progress bar that drew more than a part holds leaves only its last state,
// not one state stuck to the next.
func TestLogPartOfALongProgressBar(t *testing.T) {
	var bar strings.Builder
	for i := range 15_000 { // 11 bytes each
		fmt.Fprintf(&bar, "\r%05d/x ü", i)
	}
	c, _, j, add := followTestJob(t, "start\n"+bar.String())
	read := func(next int64) (text, open string, parts int) {
		t.Helper()
		for {
			p, err := c.LogPart(j.ID, next)
			if err != nil {
				t.Fatal(err)
			}
			parts++
			text, open = text+p.Text, p.Open
			if p.Next == next || p.Next == p.Size || parts > 9 {
				return text, open, parts
			}
			next = p.Next
		}
	}
	if text, open, parts := read(0); text != "start\n" || open != "14999/x ü" || parts > 5 {
		t.Fatalf("from the start: %q, open %q, %d parts", text, open, parts)
	}
	if text, open, _ := read(-1); text != "" || open != "14999/x ü" {
		t.Fatalf("its end: %q, open %q", text, open)
	}
	add("\rdone\nnext\n")
	if text, open, _ := read(0); text != "start\ndone\nnext\n" || open != "" {
		t.Fatalf("over: %q, open %q", text, open)
	}
}

// A line longer than a part is cut, between two characters.
func TestLogPartCutsAnEndlessLine(t *testing.T) {
	c, _, j, add := followTestJob(t, "")
	add("x" + strings.Repeat("€", MaxLogPart)) // 3 bytes each, and none starts at a round number
	_, raw, err := c.logPart(j.ID, 0, MaxLogPart)
	if s := string(raw); err != nil || len(raw) > MaxLogPart || len(raw) < MaxLogPart-3 || s != strings.ToValidUTF8(s, "?") {
		t.Fatalf("its start: %d bytes, %v", len(raw), err)
	}
	p, raw, err := c.logPart(j.ID, -1, 1000)
	if s := string(raw); err != nil || s != strings.Repeat("€", len(raw)/3) || len(raw) < 997 || p.Next != p.Size {
		t.Fatalf("its end: %+v %q %v", p, raw, err)
	}
	add("\n")
	if p, raw, err = c.logPart(j.ID, -1, 1000); err != nil || !strings.HasSuffix(string(raw), "€\n") || p.Next != p.Size {
		t.Fatalf("ended: %+v %q %v", p, raw, err)
	}
}

// Asked for a part, the coordinator sends no more than MaxLogPart; asked as
// before, all of the log.
func TestLogRouteBoundsAPart(t *testing.T) {
	c, _, j, _ := followTestJob(t, strings.Repeat("0123456789abcde\n", 10_000))
	for query, want := range map[string]struct{ code, bytes int }{
		"":                                 {200, 160_000},
		"?offset=16":                       {200, 160_000},
		"?tail=32":                         {200, 32},
		"?tail=40":                         {200, 32},
		"?tail=9999999":                    {200, MaxLogPart},
		"?offset=0&limit=9999999":          {200, MaxLogPart},
		"?offset=159984&limit=100":         {200, 16},
		"?tail=0":                          {400, -1},
		"?tail=-5":                         {400, -1},
		"?tail=x":                          {400, -1},
		"?limit=10":                        {400, -1},
		"?offset=-1&limit=10":              {400, -1},
		"?offset=99999999999999999&tail=1": {200, 1},
	} {
		w := httptest.NewRecorder()
		c.routes().ServeHTTP(w, httptest.NewRequest("GET", "/jobs/"+j.ID+"/logs"+query, nil))
		if w.Code != want.code || want.bytes >= 0 && w.Body.Len() != want.bytes {
			t.Errorf("%q: %d, %d bytes, want %+v", query, w.Code, w.Body.Len(), want)
		}
		if part := w.Header().Get(logNextHeader) != ""; part != (strings.Contains(query, "tail") || strings.Contains(query, "limit")) && w.Code == 200 {
			t.Errorf("%q: says it is a part: %v", query, part)
		}
	}
}

// An older coordinator sends the whole log: say so, and don't read it.
func TestLogPartNeedsANewerCoordinator(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "all of it") }))
	defer srv.Close()
	client := &Client{base: srv.URL, http: srv.Client()}
	if p, err := client.LogPart(context.Background(), "j", -1); err == nil || !strings.Contains(err.Error(), "the coordinator runs an older Takt") {
		t.Fatalf("%+v %v", p, err)
	}
}
