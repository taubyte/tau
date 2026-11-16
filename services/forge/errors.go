package forge

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
)

// errors.go is forge's one code table: everything answered to the internet goes
// through respond.

// httpError is an answer this package decided on. Its message never echoes the
// caller's input.
type httpError struct {
	status int
	msg    string
	// retryAfter is how long the caller should wait, when this answer knows. Only a
	// rate limit does.
	retryAfter time.Duration
}

func (e *httpError) Error() string { return fmt.Sprintf("%d %s", e.status, e.msg) }

func problem(status int, msg string) *httpError { return &httpError{status: status, msg: msg} }

// tooManyRequests is the answer to a limited caller, with the limiter's refill
// period as Retry-After.
func tooManyRequests(after time.Duration) *httpError {
	return &httpError{status: http.StatusTooManyRequests, msg: "too many requests", retryAfter: after}
}

// ignored answers a genuine delivery this cloud builds nothing for: accepted so
// the git host does not redeliver, with the reason in X-Build-Ignored.
func ignored(reason string) error { return problem(http.StatusAccepted, reason) }

var (
	// errDenied is an absent hook and a bad signature alike, so a project id's
	// linkage is not revealed.
	errDenied = problem(http.StatusNotFound, "not found")

	// errUnavailable is a question this node could not get answered: a git host
	// redelivers it.
	errUnavailable = problem(http.StatusServiceUnavailable, "try again later")

	// errUnconfigured is a hook this cloud cannot check a delivery against.
	errUnconfigured = problem(http.StatusInternalServerError, "hook is not configured")

	// errKeyRefused is a link whose deploy key does not read its repository, said to
	// a delivery its hook signed: whoever reads the git host's delivery log is who
	// installs the key.
	errKeyRefused = problem(http.StatusConflict, "the link is not proven: its deploy key does not read the repository")
)

// respond writes err as a status and a small json body; a decided answer wins over
// a translated one.
func respond(w http.ResponseWriter, err error) {
	var decided *httpError
	if errors.As(err, &decided) {
		// A 202 carries no error body: it tells a git host not to redeliver.
		if decided.status == http.StatusAccepted {
			accepted(w, decided.msg)
			return
		}
		// Seconds, floored: Retry-After is an integer count, and a limiter whose
		// period rounds to zero is one nobody has to wait for.
		if seconds := int(decided.retryAfter.Seconds()); seconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
		}
		writeJSON(w, decided.status, map[string]string{"error": decided.msg})
		return
	}
	respond(w, translate(err))
}

// translate is plm's answer to a verified push as the git host is told it. A push
// plm refuses is one it builds nothing for, which no redelivery changes; one it
// could not take yet is redelivered.
func translate(err error) *httpError {
	if refusedForGood(err) {
		return problem(http.StatusAccepted, "not built here")
	}
	switch connect.CodeOf(err) {
	case connect.CodeResourceExhausted:
		return problem(http.StatusServiceUnavailable, "busy")
	case connect.CodeUnavailable:
		return problem(http.StatusServiceUnavailable, "no plm node available")
	case connect.CodeDeadlineExceeded:
		return problem(http.StatusGatewayTimeout, "upstream timeout")
	default:
		// Never the upstream's own words: a stranger learns that this cloud is
		// unhappy, not which of its services is.
		return problem(http.StatusBadGateway, "upstream failure")
	}
}

// refusedForGood is plm refusing a push in a way no second try changes.
func refusedForGood(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeFailedPrecondition, connect.CodeInvalidArgument, connect.CodeNotFound:
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	// No sniffing, so a json error body never renders as html.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// accepted is a delivery's whole answer: a status and nothing else. A verified
// delivery proves a hook secret, not read access to this cloud's state.
func accepted(w http.ResponseWriter, reason string) {
	if reason != "" {
		w.Header().Set("X-Build-Ignored", reason)
	}
	w.WriteHeader(http.StatusAccepted)
}
