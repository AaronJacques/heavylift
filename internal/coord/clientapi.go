package coord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// The client API (submit, status, wait, logs, cancel, machines, sleep and
// wake) is served twice: on the coordinator's Unix socket for its own
// machine, and under ClientPath on the port workers dial in on, for the CLI
// and MCP on every other joined machine. There a request carries that
// machine's worker token, so nothing new is handed out: the identity the
// join line wrote for the worker is the identity of its CLI too.

// pendingTokenWait is how long a request with a join token no worker has
// connected with yet waits for the worker (remoteClientAPI).
var pendingTokenWait = 10 * time.Second

type clientMachineKey struct{}

// clientMachine is the joined machine a request came from over HTTPS, or ""
// for the coordinator's own socket.
func clientMachine(r *http.Request) string {
	name, _ := r.Context().Value(clientMachineKey{}).(string)
	return name
}

// remoteClientAPI serves the client API to joined machines: a token that
// names a joined, unrevoked machine, or 401.
func (c *Coordinator) remoteClientAPI() http.Handler {
	mux := http.NewServeMux()
	c.addRoutes(mux, true)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Takt-Version", model.BuildVersion)
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		name := ""
		if ok && tok != "" {
			name = c.tokens.machineFor(tok)
			// Right after a join the machine's CLI can ask before its
			// worker has connected and bound the token to its name: it
			// waits for that a little, then says what is going on.
			for deadline := time.Now().Add(pendingTokenWait); name == "" && c.tokens.pending(tok); {
				if time.Now().After(deadline) {
					http.Error(w, "this machine joined the fleet, and its worker hasn't connected to the coordinator yet: try again in a few seconds (if it stays this way, the worker's log on this machine says why)", http.StatusServiceUnavailable)
					return
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
				name = c.tokens.machineFor(tok)
			}
		}
		if name == "" {
			http.Error(w, "unknown or revoked token: this machine isn't part of a Takt fleet; run the join command from the coordinator (takt join-command)", http.StatusUnauthorized)
			return
		}
		// A job VM's token is its worker's, for one job: the worker links up
		// and reports events for the log, and that is all. The code the job
		// runs in the VM can read the token, so it must not be a way to
		// submit or cancel jobs, read other jobs' logs, or sleep machines.
		if c.tokens.oneJob(tok) && !(r.Method == http.MethodPost && r.URL.Path == "/worker/event") {
			http.Error(w, "this token belongs to one job's VM, which can't use Takt's client API", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientMachineKey{}, name)))
	})
}

// MaxBundleBytes bounds one snapshot upload.
const MaxBundleBytes = 4 << 30

func (c *Coordinator) bareRepo(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !gitship.ValidRepoID.MatchString(id) {
		http.Error(w, "bad repository id", http.StatusBadRequest)
		return "", false
	}
	bare, err := snapshotStore(c.stateDir, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return "", false
	}
	return bare, true
}

// snapshotStore is the bare repository for repoID's snapshots. It refuses
// one that would hold the whole project once the project has sent snapshots
// under takt.yml's exclude: asked first, it does so before any file travels.
func snapshotStore(stateDir, repoID string) (string, error) {
	repos := filepath.Join(stateDir, "repos")
	if err := os.MkdirAll(repos, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(repos, repoID+".git"), gitship.CheckStore(repos, repoID)
}

// arrived says a snapshot is in bare, the store of repository id. Only now
// does one under exclude shut out those without: asking for a store by its
// name (repoHaves) must not.
func arrived(w http.ResponseWriter, bare, id string) {
	if err := gitship.ClaimStore(filepath.Dir(bare), id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"}, nil)
}

// repoHaves lists the newest snapshots the coordinator holds of a
// repository, so a remote submitter bundles only what is new.
func (c *Coordinator) repoHaves(w http.ResponseWriter, r *http.Request) {
	bare, ok := c.bareRepo(w, r)
	if !ok {
		return
	}
	haves := gitship.Haves(bare, 64)
	if haves == nil {
		haves = []string{}
	}
	writeJSON(w, haves, nil)
}

// repoBundle takes a remote submitter's snapshot bundle into the bare
// repository workers are shipped from, as a local push would.
func (c *Coordinator) repoBundle(w http.ResponseWriter, r *http.Request) {
	bare, ok := c.bareRepo(w, r)
	if !ok {
		return
	}
	if err := os.MkdirAll(filepath.Join(c.stateDir, "repos"), 0o755); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	f, err := os.CreateTemp(filepath.Join(c.stateDir, "repos"), "upload-*.bundle")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer os.Remove(f.Name())
	up := c.uploading(r)
	defer c.uploaded(up)
	_, err = io.Copy(f, countingReader{http.MaxBytesReader(w, r.Body, MaxBundleBytes), &up.bytes})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		http.Error(w, "upload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := gitship.ReceiveBundle(bare, f.Name()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	arrived(w, bare, r.PathValue("id"))
}

// upload is a bundle on its way in for a job that is not submitted yet.
type upload struct {
	model.Upload
	bytes atomic.Int64
}

type countingReader struct {
	io.Reader
	n *atomic.Int64
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n.Add(int64(n))
	return n, err
}

// uploading notes a bundle request that says which job it is for, for as
// long as the request lasts: nothing to expire when a submitter vanishes.
// An older submitter names no job, and its upload stays out of the queue.
func (c *Coordinator) uploading(r *http.Request) *upload {
	q := r.URL.Query()
	up := &upload{}
	if q.Get("name") == "" {
		return up
	}
	total, _ := strconv.ParseInt(q.Get("estimate"), 10, 64)
	up.Upload = uploadOf(r)
	up.TotalBytes = max(0, total)
	c.uploadsMu.Lock()
	if c.uploads == nil {
		c.uploads = map[*upload]bool{}
	}
	c.uploads[up] = true
	c.uploadsMu.Unlock()
	return up
}

// uploadOf is the upload r is part of: the job its query names, and who
// sends it.
func uploadOf(r *http.Request) model.Upload {
	q := r.URL.Query()
	prio, _ := strconv.Atoi(q.Get("priority"))
	return model.Upload{
		Name: clip(q.Get("name")), Project: clip(q.Get("project")), RequestedBy: clip(q.Get("by")), Submitter: clientMachine(r),
		Priority:  model.Priority(min(max(prio, int(model.PriorityIdle)), int(model.PriorityShip))),
		StartedAt: time.Now(),
	}
}

// clip bounds what a client has the queue show.
func clip(v string) string {
	if len(v) > 200 {
		v = v[:200]
	}
	return v
}

func (c *Coordinator) uploaded(up *upload) {
	c.uploadsMu.Lock()
	delete(c.uploads, up)
	c.uploadsMu.Unlock()
}

// Uploads lists the snapshots and data folders arriving now, oldest first.
func (c *Coordinator) Uploads() []model.Upload { return c.uploadsAt(time.Now()) }

func (c *Coordinator) uploadsAt(now time.Time) []model.Upload {
	out := c.data.uploads(now)
	c.uploadsMu.Lock()
	for up := range c.uploads {
		u := up.Upload
		u.Bytes = up.bytes.Load()
		out = append(out, u)
	}
	c.uploadsMu.Unlock()
	for i, u := range out {
		out[i].WaitShort, out[i].WaitReason = u.Progress(), model.UploadReason(u)
	}
	slices.SortFunc(out, func(a, b model.Upload) int { return a.StartedAt.Compare(b.StartedAt) })
	return out
}

// repoSetRef names a commit the coordinator already has (a base branch it
// got with an earlier snapshot).
func (c *Coordinator) repoSetRef(w http.ResponseWriter, r *http.Request) {
	bare, ok := c.bareRepo(w, r)
	if !ok {
		return
	}
	var in struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := gitship.SetRef(bare, in.Ref, in.SHA); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	arrived(w, bare, r.PathValue("id"))
}
