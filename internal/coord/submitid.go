package coord

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"

	"takt.now/takt/internal/model"
)

// A client may name the job it submits, so that it can ask again after an
// answer it never got: the same submit under the same id is the same job.
// An id names the job's log, artifacts and units, so only the form
// newJobID makes is taken.

var jobIDPattern = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)

// submitHeader is on every reply of a coordinator that takes a submit sent
// again under its id as the same job: a client asks again only then.
const (
	submitHeader     = "X-Takt-Submit"
	submitIdempotent = "idempotent"
)

// statusError is a refusal with the HTTP status that says what kind.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string { return e.msg }

// submitHash is what makes two submits one: everything the client asked
// for. The sealed secrets are in neither the job's JSON nor this.
func submitHash(j model.Job) string {
	raw, err := json.Marshal(j)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// submitted is the job an earlier submit of j made: found when it is this
// one sent again, and an error when the id belongs to another job.
func (c *Coordinator) submitted(j model.Job) (earlier model.Job, found bool, err error) {
	earlier, found, err = c.store.GetJob(j.ID)
	if err != nil || !found {
		return model.Job{}, false, err
	}
	if earlier.SubmitHash == "" || earlier.SubmitHash != j.SubmitHash || earlier.Submitter != j.Submitter {
		return model.Job{}, false, &statusError{http.StatusConflict, "job id " + j.ID + " belongs to another job"}
	}
	return earlier, true, nil
}
