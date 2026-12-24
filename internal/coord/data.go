package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// A job's data folders go from its submitter through the coordinator to the
// machine that will run it, before the job is submitted. The coordinator
// passes them on as they arrive: it keeps nothing of them, in memory or on
// its disk, and logs no file's name. What a machine has whole is on its
// record (model.Machine.Data).

const (
	// maxDataPack and maxDataManifest bound a request: a pack is 64 MiB of
	// files and a line for each.
	maxDataPack     = 80 << 20
	maxDataManifest = 64 << 20
	// maxDataRequests go on at once; the others wait, their bodies unread.
	maxDataRequests = 8
	// dataQuietAfter is when a submitter that sends nothing more is said to
	// have gone quiet, and dataForgetAfter when its row leaves the queue.
	dataQuietAfter  = time.Minute
	dataForgetAfter = 15 * time.Minute
	// dataAwakeFor is how long a machine stays awake after data came: the
	// next pack, or the job, is on its way.
	dataAwakeFor = 2 * time.Minute
)

// dataStall is how long a request waits for the submitter's next byte. A
// laptop that fell asleep would hold its place until TCP gave up on it.
var dataStall = time.Minute

// dataRelay is what the coordinator knows of the data folders on their way.
type dataRelay struct {
	slots chan bool // one for each request going on

	mu    sync.Mutex
	packs map[string]chan bool // machine -> one for each pack going to it
	busy  map[string]int       // machine -> its requests
	last  map[string]time.Time // machine -> when the last one ended
	rows  map[string]*dataRow  // by submitter and session

	// fresh is what each machine just got; under Coordinator.mu.
	fresh map[string][]freshData
}

// freshData is a data set a machine has since at.
type freshData struct {
	model.DataHolding
	at time.Time
}

// dataRow is a data folder on its way, in the queue from its first pack until
// it is whole: nobody holds a connection open between two packs.
type dataRow struct {
	model.Upload
	there  int64 // bytes that arrived whole
	flying int64 // bytes of the packs on their way
	active int
	last   time.Time // when something of it last came
}

func newDataRelay() *dataRelay {
	return &dataRelay{
		slots: make(chan bool, maxDataRequests),
		packs: map[string]chan bool{}, busy: map[string]int{}, last: map[string]time.Time{},
		rows: map[string]*dataRow{}, fresh: map[string][]freshData{},
	}
}

// receiving says whether data goes to the machine, or did a moment ago.
func (d *dataRelay) receiving(machine string, now time.Time) bool {
	return d.keepsAwake(machine, now) != ""
}

// keepsAwake is why the machine must not sleep over data, after its name, or
// "": some goes there, or did a moment ago (dataAwakeFor).
func (d *dataRelay) keepsAwake(machine string, now time.Time) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.last[machine]
	left := dataAwakeFor - now.Sub(at)
	switch {
	case d.busy[machine] > 0:
		return "is receiving data for a job; it can sleep once that is there"
	case ok && left > 0:
		return "just got data for a job, or is about to; when no more comes, it can sleep in " + model.IdleWords(max(left.Round(time.Second), time.Second))
	}
	return ""
}

// expect keeps the machine awake for data about to come.
func (d *dataRelay) expect(machine string, now time.Time) {
	d.mu.Lock()
	d.last[machine] = now
	d.mu.Unlock()
}

// enter takes a place for a request to the machine, or waits for one. A
// machine gets no more packs at once than may stall and leave its link
// working.
func (d *dataRelay) enter(ctx context.Context, machine string, pack bool) (leave func(), err error) {
	var mine chan bool
	d.mu.Lock()
	if pack {
		if mine = d.packs[machine]; mine == nil {
			mine = make(chan bool, link.MaxStalled)
			d.packs[machine] = mine
		}
	}
	d.busy[machine]++
	d.mu.Unlock()
	left := func() {
		d.mu.Lock()
		d.busy[machine]--
		d.last[machine] = time.Now()
		d.mu.Unlock()
	}
	if pack {
		select {
		case mine <- true:
		case <-ctx.Done():
			left()
			return nil, ctx.Err()
		}
	}
	select {
	case d.slots <- true:
	case <-ctx.Done():
		if pack {
			<-mine
		}
		left()
		return nil, ctx.Err()
	}
	return func() {
		<-d.slots
		if pack {
			<-mine
		}
		left()
	}, nil
}

// dataBody is the body of a data request on its way to a worker.
type dataBody struct {
	in      io.Reader
	conn    *http.ResponseController
	arrived func(n int)

	mu     sync.Mutex
	n      int64 // the bytes that came
	until  time.Time
	err    error // why it ended early
	closed bool
}

func (b *dataBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, errors.New("the request is over")
	}
	if now := time.Now(); b.until.Sub(now) < dataStall*9/10 {
		b.until = now.Add(dataStall)
		_ = b.conn.SetReadDeadline(b.until)
	}
	b.mu.Unlock()
	n, err := b.in.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return n, err // r's handler is done, and its connection may be on to the next
	}
	b.n += int64(n)
	b.arrived(n)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err // at the end, net/http lifts the deadline
}

// end keeps the link from reading on. It says how much came, and why it
// ended early if it did.
func (b *dataBody) end() (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		_ = b.conn.SetReadDeadline(time.Time{})
	}
	return b.n, b.err
}

// dataOutput passes on what a worker answers as it comes: a list of missing
// files can be 40 MB. It answers nothing before the first byte, so an error
// that came instead still gets its status.
type dataOutput struct {
	w       http.ResponseWriter
	started bool
}

func (o *dataOutput) Write(p []byte) (int, error) {
	if !o.started {
		o.started = true
		o.w.Header().Set("Content-Type", dataList)
	}
	return o.w.Write(p)
}

// dataList is the content type of a list of missing files.
const dataList = "text/plain; charset=utf-8"

// addDataRoutes are the client API's calls for data folders.
func (c *Coordinator) addDataRoutes(mux *http.ServeMux, wrap func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /data/plan", wrap(func(w http.ResponseWriter, r *http.Request) {
		var j model.Job
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		j.Submitter = clientMachine(r)
		plan, err := c.PlanData(j)
		writeJSON(w, plan, err)
	}))
	// missing answers a line for each file of the manifest that isn't there:
	// its hash, and how many bytes of it are.
	mux.HandleFunc("POST /data/{machine}/{side}/missing", wrap(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		args := []string{q.Get("folder")}
		if extra := q.Get("extra"); extra != "" {
			args = append(args, extra)
		}
		out := &dataOutput{w: w}
		if c.passData(w, r, "data-missing", args, out, nil) && !out.started {
			w.Header().Set("Content-Type", dataList) // nothing is missing
		}
	}))
	mux.HandleFunc("POST /data/{machine}/{side}/blobs", wrap(func(w http.ResponseWriter, r *http.Request) {
		var put dataset.PutResult
		if c.passData(w, r, "data-put", nil, nil, &put) {
			writeJSON(w, put, nil)
		}
	}))
	// commit answers the set as the machine has it now, as JSON, or the list
	// missing answers.
	mux.HandleFunc("POST /data/{machine}/{side}/commit", wrap(func(w http.ResponseWriter, r *http.Request) {
		var done worker.DataCommitted
		if !c.passData(w, r, "data-commit", []string{r.URL.Query().Get("label")}, &dataOutput{w: w}, &done) || done.Holding == nil {
			return
		}
		done.Holding.Side = r.PathValue("side")
		if err := c.dataCommitted(r.PathValue("machine"), *done.Holding); err != nil {
			writeJSON(w, nil, err)
			return
		}
		c.dataArrived(r)
		writeJSON(w, done.Holding, nil)
	}))
	mux.HandleFunc("POST /data/{machine}/{side}/verify", wrap(func(w http.ResponseWriter, r *http.Request) {
		var found dataset.VerifyResult
		if c.passData(w, r, "data-verify", nil, nil, &found) {
			writeJSON(w, found, nil)
		}
	}))
}

// passData passes r's body to the worker it names as call, and what that
// answers to out and result. It says whether that worked; if not, it has
// answered r: with 503 when the same request may work in a moment.
func (c *Coordinator) passData(w http.ResponseWriter, r *http.Request, call string, args []string, out *dataOutput, result any) bool {
	name, side := r.PathValue("machine"), r.PathValue("side")
	if from := clientMachine(r); name != from && c.submitOff(from) {
		http.Error(w, fmt.Sprintf("%s may not send data to other machines (it isn't trusted). %s", from, submitFix(from)), http.StatusForbidden)
		return false
	}
	if m, ok, err := c.store.GetMachine(name); err != nil || !ok || m.EphemeralJob != "" {
		http.Error(w, fmt.Sprintf("no machine named %q", name), http.StatusNotFound)
		return false
	}
	if side != model.DataOnHost && side != model.DataInVM {
		http.Error(w, "bad side of a machine", http.StatusBadRequest)
		return false
	}
	pack, limit := call == "data-put", int64(maxDataManifest)
	if pack {
		limit = maxDataPack
	}
	row := c.data.row(r, pack, time.Now())
	defer c.data.rest(row)
	leave, err := c.data.enter(r.Context(), name, pack)
	if err != nil {
		return false // the submitter is gone
	}
	defer leave()

	body := &dataBody{in: http.MaxBytesReader(w, r.Body, limit), conn: http.NewResponseController(w),
		arrived: func(n int) { c.data.arrived(row, n, pack) }}
	var to io.Writer
	if out != nil {
		to = out
	}
	err = c.hub.Call(r.Context(), name, append([]string{call, side}, args...), body, to, result)
	got, cut := body.end()
	if pack {
		put := result.(*dataset.PutResult)
		c.data.landed(row, got, err == nil && !put.Full)
	}
	if err == nil {
		return true
	}
	if out != nil && out.started {
		panic(http.ErrAbortHandler) // half a list must not read as a whole one
	}
	status, msg := dataError(name, call, cut, err)
	http.Error(w, msg, status)
	return false
}

// dataError is the answer to a request that failed with err, or whose body
// ended early for cut.
func dataError(machine, call string, cut, err error) (status int, msg string) {
	var big *http.MaxBytesError
	switch {
	case errors.As(cut, &big):
		return http.StatusRequestEntityTooLarge, fmt.Sprintf("more than %d MB in one request", big.Limit>>20)
	case cut != nil:
		return http.StatusRequestTimeout, "the data stopped coming: " + cut.Error()
	case errors.Is(err, link.ErrNotConnected):
		return http.StatusServiceUnavailable, machine + " isn't connected"
	case link.LinkFailed(err):
		return http.StatusServiceUnavailable, "the link to " + err.Error()
	case strings.HasPrefix(err.Error(), machine+" refused "):
		return http.StatusConflict, machine + " " + sched.TooOldForData
	}
	return http.StatusConflict, strings.TrimPrefix(err.Error(), machine+" "+call+": ")
}

// maxDataFolders is how many data folders one job may have.
const maxDataFolders = config.MaxDataFolders

// checkData refuses a job whose data folders a worker couldn't place safely:
// paths that leave its checkout, or that lie in one another or in a
// repository beside it (checkWith comes first). A --here job has its folders.
func checkData(j *model.Job) error {
	if j.Here {
		j.Data, j.DataDirs = nil, nil
		return nil
	}
	if len(j.Data) > maxDataFolders || len(j.DataDirs) > maxDataFolders {
		return &statusError{http.StatusBadRequest, fmt.Sprintf("more than %d data folders", maxDataFolders)}
	}
	for _, d := range j.DataDirs {
		if !dataset.ValidPath(d) || !gitship.ValidPlace(d) {
			return &statusError{http.StatusBadRequest, fmt.Sprintf("bad data folder %q", d)}
		}
	}
	var taken []string
	for _, w := range j.With {
		taken = append(taken, strings.ToLower(w.Path))
	}
	for _, d := range j.Data {
		if !dataset.ValidID(d.ID) || !dataset.ValidPath(d.Path) || !gitship.ValidPlace(d.Path) || d.Files < 0 || d.Bytes < 0 {
			return &statusError{http.StatusBadRequest, fmt.Sprintf("bad data folder %q", d.Path)}
		}
		// Some machines take Data and data for one folder.
		place := strings.ToLower(path.Join(j.RepoPath, d.Path))
		for _, t := range taken {
			if place == t || strings.HasPrefix(place, t+"/") || strings.HasPrefix(t, place+"/") {
				return &statusError{http.StatusBadRequest, fmt.Sprintf("the data folder %q overlaps another data folder or repository of the job", d.Path)}
			}
		}
		taken = append(taken, place)
	}
	return nil
}

// --- What a machine has --------------------------------------------------------

// dataCommitted enters a data set a machine has whole now on its record, for
// the job about to be submitted: its next probe may be on its way already,
// with what was there before.
func (c *Coordinator) dataCommitted(name string, h model.DataHolding) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok, err := c.store.GetMachine(name)
	if err != nil {
		return err
	}
	if !ok {
		return &statusError{http.StatusNotFound, fmt.Sprintf("no machine named %q", name)}
	}
	now := time.Now()
	c.data.fresh[name] = append(slices.DeleteFunc(c.data.fresh[name], func(f freshData) bool {
		return sameData(f.DataHolding, h) || now.Sub(f.at) > 4*ProbeTimeout // no probe is that old
	}), freshData{h, now})
	return c.store.SetData(name, withData(m.Data, h))
}

func sameData(a, b model.DataHolding) bool { return a.ID == b.ID && a.Side == b.Side }

// withData is data with h in it, once.
func withData(data []model.DataHolding, h model.DataHolding) []model.DataHolding {
	return append(slices.DeleteFunc(slices.Clone(data), func(o model.DataHolding) bool { return sameData(o, h) }), h)
}

// keepFreshDataLocked puts back on m, as a probe asked at asked says it is,
// the data sets that got whole there since: the worker may have looked before.
func (c *Coordinator) keepFreshDataLocked(m *model.Machine, asked time.Time) {
	for _, f := range c.data.fresh[m.Name] {
		if f.at.After(asked) && !slices.ContainsFunc(m.Data, func(h model.DataHolding) bool { return sameData(h, f.DataHolding) }) {
			m.Data = append(m.Data, f.DataHolding)
		}
	}
}

// hasData says how many of the data sets ids are on side of m.
func hasData(m model.Machine, side string, ids map[string]bool) (n int) {
	for _, h := range m.Data {
		if h.Side == side && ids[h.ID] {
			n++
		}
	}
	return n
}

// dataPins are the data sets each machine keeps for jobs, as <side>/<id>:
// those of the jobs running there, and of all that wait.
func (c *Coordinator) dataPins(machines []model.Machine) (map[string][]string, bool) {
	jobs, err := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)
	if err != nil {
		return nil, false
	}
	pins := map[string][]string{}
	for _, m := range machines {
		for _, j := range jobs {
			if j.State == model.StateRunning && j.Machine != m.Name {
				continue
			}
			for _, d := range j.Data {
				if pin := sched.DataSide(m, j) + "/" + d.ID; !slices.Contains(pins[m.Name], pin) {
					pins[m.Name] = append(pins[m.Name], pin)
				}
			}
		}
	}
	return pins, true
}

// --- The queue's rows ------------------------------------------------------------

// DataSession names a data folder on its way for the queue. The client makes
// one for each folder it sends and passes it with every request of it.
type DataSession struct {
	Token  string // random
	Folder string // from the repository's root
	Total  int64  // the bytes to send in all
	Sent   int64  // those the machine took so far
}

// Query is s in a request's query, with the job in ctx (ForJob).
func (s DataSession) Query(ctx context.Context) url.Values {
	q := url.Values{}
	if j, _ := ctx.Value(uploadKey{}).(*model.Job); j != nil {
		q = jobQuery(j)
	}
	q.Set("session", s.Token)
	q.Set("folder", s.Folder)
	q.Set("total", strconv.FormatInt(s.Total, 10))
	q.Set("sent", strconv.FormatInt(s.Sent, 10))
	return q
}

func dataRowKey(r *http.Request) string {
	if token := r.URL.Query().Get("session"); token != "" && len(token) <= 100 {
		return clientMachine(r) + "/" + token
	}
	return ""
}

// row is the queue's row for the folder r brings something of, or nil. Only a
// pack makes one: a folder that is there already never shows.
func (d *dataRelay) row(r *http.Request, pack bool, now time.Time) *dataRow {
	key := dataRowKey(r)
	if key == "" {
		return nil
	}
	q := r.URL.Query()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetLocked(now)
	row := d.rows[key]
	if row == nil {
		if !pack {
			return nil
		}
		row = &dataRow{Upload: uploadOf(r)}
		row.Folder, row.To = clip(q.Get("folder")), r.PathValue("machine")
		d.rows[key] = row
	}
	if total, _ := strconv.ParseInt(q.Get("total"), 10, 64); total > 0 {
		row.TotalBytes = total
	}
	if sent, _ := strconv.ParseInt(q.Get("sent"), 10, 64); sent > row.there {
		row.there = sent // this coordinator may be newer than the transfer
	}
	row.active++
	row.last = now
	return row
}

func (d *dataRelay) arrived(row *dataRow, n int, pack bool) {
	if row == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	row.last = time.Now()
	if pack {
		row.flying += int64(n)
	}
}

// landed counts a pack of size bytes as there, or as lost on its way.
func (d *dataRelay) landed(row *dataRow, size int64, ok bool) {
	if row == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	row.flying -= size
	if ok {
		row.there += size
	}
}

func (d *dataRelay) rest(row *dataRow) {
	if row == nil {
		return
	}
	d.mu.Lock()
	row.active--
	d.mu.Unlock()
}

func (d *dataRelay) forgetLocked(now time.Time) {
	for key, row := range d.rows {
		if row.active == 0 && now.Sub(row.last) >= dataForgetAfter {
			delete(d.rows, key)
		}
	}
}

// dataArrived takes the row of r's folder, whole now, out of the queue.
func (c *Coordinator) dataArrived(r *http.Request) {
	c.data.mu.Lock()
	delete(c.data.rows, dataRowKey(r))
	c.data.mu.Unlock()
}

// uploads lists the data folders on their way.
func (d *dataRelay) uploads(now time.Time) []model.Upload {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetLocked(now)
	var out []model.Upload
	for _, row := range d.rows {
		u := row.Upload
		u.Bytes = row.there + row.flying
		if quiet := now.Sub(row.last); row.active == 0 && quiet >= dataQuietAfter {
			u.QuietSec = int64(quiet / time.Second)
		}
		out = append(out, u)
	}
	return out
}
