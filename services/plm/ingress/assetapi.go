package ingress

import (
	"context"
	"errors"
	"io"
	"net/http"

	builderclient "github.com/taubyte/tau/services/builder/client"
)

// assetapi.go reads back the log a finished run left, by its record key, authorized
// as the job is and looked up in its own map. No caller ever names a cid. What a
// build made is the registry's, read by the workers that run it.

// handleJobLog is GET /job/{jid}/logs/{key}: one finished run's log, its events as
// JSON, one object per line, the way /job/{jid}/logs serves a run.
func (s *Service) handleJobLog(w http.ResponseWriter, r *http.Request, token, jobID string) {
	key, err := pathID(r, "key")
	if err != nil {
		respond(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.CallTimeout)
	defer cancel()
	job, err := s.mayTouchJob(ctx, token, jobID, toSee)
	if err != nil {
		respond(w, err)
		return
	}
	cid := job.GetLogs()[key]
	if cid == "" {
		respond(w, errDenied)
		return
	}
	// The read outlives CallTimeout: a log is as long as its run made it, and the
	// transfer is bounded by the caller hanging up.
	stored, err := s.assets.Read(r.Context(), cid)
	if err != nil {
		s.log("reading %s of job %s: %v", cid, jobID, err)
		respond(w, unread(err))
		return
	}
	content := asEvents(stored)
	defer content.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	n, err := io.Copy(w, content)
	if err == nil {
		return
	}
	s.log("relaying %s of job %s: %v", cid, jobID, err)
	if n == 0 {
		respond(w, unread(err))
		return
	}
	// The status is already sent, so the response is cut rather than ended: what a
	// client read of it cannot pass for all of it.
	panic(http.ErrAbortHandler)
}

// asEvents is a stored log read as its events, each a line of JSON.
func asEvents(stored io.ReadCloser) io.ReadCloser {
	content := builderclient.Decompressed(stored)
	r, w := io.Pipe()
	go func() {
		defer content.Close()
		events := builderclient.ReadLog(content, 0)
		for {
			ev, err := events.Next()
			if errors.Is(err, io.EOF) {
				w.Close()
				return
			}
			if err != nil {
				w.CloseWithError(err)
				return
			}
			raw, err := jobJSON.Marshal(ev)
			if err == nil {
				_, err = w.Write(append(raw, '\n'))
			}
			if err != nil {
				w.CloseWithError(err)
				return
			}
		}
	}()
	return r
}

type cloudResponse struct {
	Fqdn string `json:"fqdn"`
}

// handleCloud is GET /cloud: the name this cloud serves under, which every
// generated name ends in. A bearer is asked for, as everywhere else: what
// this process tells a stranger about itself is nothing.
func (s *Service) handleCloud(w http.ResponseWriter, r *http.Request) {
	token, err := bearer(r)
	if err != nil {
		respond(w, err)
		return
	}
	if !s.globalJobs.allow() || !s.allowCaller(token) {
		respond(w, tooManyRequests(s.cfg.CallerRate.Per))
		return
	}
	if s.cloudFqdn == "" {
		respond(w, problem(http.StatusServiceUnavailable, "this plm node was given no cloud fqdn"))
		return
	}
	writeJSON(w, http.StatusOK, cloudResponse{Fqdn: s.cloudFqdn})
}
