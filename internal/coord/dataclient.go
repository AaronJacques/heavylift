package coord

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// The client's side of data.go. Each call is one request: what to send
// next, and when to try again, is its caller's. A *RefusedError with status
// 503 and an *UnreachableError pass; after either, or a pack that wasn't
// taken, DataMissing says what is still to send.

// DataTarget is where on a machine a data folder goes (DataPlan).
type DataTarget struct {
	Machine, Side string
}

// PlanData asks where the data folders of j go. A coordinator from before
// them answers with a *SkewError.
func (c *Client) PlanData(ctx context.Context, j model.Job) (DataPlan, error) {
	var plan DataPlan
	err := c.doJSON(ctx, "POST", "/data/plan", j, &plan)
	return plan, err
}

// DataMissing says what of m, the folder s names, isn't at t. It fails when
// the disk there has no room for that and extra bytes more.
func (c *Client) DataMissing(ctx context.Context, t DataTarget, m dataset.Manifest, s DataSession, extra int64) ([]dataset.Wanted, error) {
	return c.dataMissing(ctx, t, m, s, strconv.FormatInt(extra, 10))
}

// DataLook is DataMissing for whoever sends nothing now: it asks for no
// room, so nothing at t goes for it.
func (c *Client) DataLook(ctx context.Context, t DataTarget, m dataset.Manifest, s DataSession) ([]dataset.Wanted, error) {
	return c.dataMissing(ctx, t, m, s, worker.DataLook)
}

func (c *Client) dataMissing(ctx context.Context, t DataTarget, m dataset.Manifest, s DataSession, extra string) ([]dataset.Wanted, error) {
	q := s.Query(ctx)
	q.Set("extra", extra)
	resp, err := c.sendData(ctx, t, "missing", q, bytes.NewReader(m.Encode()))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readWanted(resp.Body, m)
}

// DataPut sends pack, written with dataset.NewPackWriter.
func (c *Client) DataPut(ctx context.Context, t DataTarget, s DataSession, pack io.Reader) (dataset.PutResult, error) {
	var put dataset.PutResult
	resp, err := c.sendData(ctx, t, "blobs", s.Query(ctx), pack)
	if err != nil {
		return put, err
	}
	defer resp.Body.Close()
	return put, json.NewDecoder(resp.Body).Decode(&put)
}

// DataCommit enters m, whole at t now, as a data set the machine has: only
// then does a job find it. It returns what is missing instead when it isn't
// whole. A set that was there already is committed too: that is its last use.
func (c *Client) DataCommit(ctx context.Context, t DataTarget, m dataset.Manifest, s DataSession) (model.DataHolding, []dataset.Wanted, error) {
	var h model.DataHolding
	q := s.Query(ctx)
	q.Set("label", s.Folder)
	resp, err := c.sendData(ctx, t, "commit", q, bytes.NewReader(m.Encode()))
	if err != nil {
		return h, nil, err
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") == dataList {
		want, err := readWanted(resp.Body, m)
		if err == nil && len(want) == 0 {
			err = fmt.Errorf("%s didn't say what it has", t.Machine)
		}
		return h, want, err
	}
	return h, nil, json.NewDecoder(resp.Body).Decode(&h)
}

// DataVerify has the machine read every file of m it has. That sends nothing
// back while it lasts, a minute or more for a big folder.
func (c *Client) DataVerify(ctx context.Context, t DataTarget, m dataset.Manifest) (dataset.VerifyResult, error) {
	var found dataset.VerifyResult
	resp, err := c.sendData(ctx, t, "verify", nil, bytes.NewReader(m.Encode()))
	if err != nil {
		return found, err
	}
	defer resp.Body.Close()
	return found, json.NewDecoder(resp.Body).Decode(&found)
}

func (c *Client) sendData(ctx context.Context, t DataTarget, call string, q url.Values, body io.Reader) (*http.Response, error) {
	path := "/data/" + url.PathEscape(t.Machine) + "/" + url.PathEscape(t.Side) + "/" + call
	req, err := c.newRequest(ctx, "POST", path+"?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 400 {
		return resp, nil
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	refused := &RefusedError{Method: "POST", Path: path, Status: resp.StatusCode, Msg: strings.TrimSpace(string(msg))}
	if skew := skewOf(refused, resp.Header.Get("X-Takt-Version")); skew != nil {
		return nil, skew
	}
	return nil, refused
}

// readWanted reads a list of files of m that aren't there.
func readWanted(in io.Reader, m dataset.Manifest) ([]dataset.Wanted, error) {
	size := map[string]int64{}
	for _, f := range m.Files {
		size[f.SHA256] = f.Size
	}
	var out []dataset.Wanted
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		sha, have, _ := strings.Cut(lines.Text(), " ")
		n, err := strconv.ParseInt(have, 10, 64)
		total, ok := size[sha]
		if err != nil || !ok || n < 0 || n > total {
			return nil, fmt.Errorf("bad line in the list of missing files: %q", lines.Text())
		}
		out = append(out, dataset.Wanted{SHA256: sha, Size: total, Have: n})
	}
	return out, lines.Err()
}
