package engine

import "github.com/taubyte/tau/services/worker/client"

// The worker's contract is declared in its client package; the engine names it here,
// the same types and the same sentinels.
type (
	Target   = client.Target
	Schedule = client.Schedule
	Answers  = client.Answers
	Admits   = client.Admits
	Crons    = client.Crons
	Files    = client.Files
)

var (
	StreamProtocol     = client.StreamProtocol
	ErrNoTarget        = client.ErrNoTarget
	ErrNoOutcome       = client.ErrNoOutcome
	ErrNoRuntime       = client.ErrNoRuntime
	ErrAmbiguous       = client.ErrAmbiguous
	ErrNoArtifact      = client.ErrNoArtifact
	ErrNoAdmission     = client.ErrNoAdmission
	ErrNoCrons         = client.ErrNoCrons
	ErrNoFiles         = client.ErrNoFiles
	ErrNoConnection    = client.ErrNoConnection
	ErrUnreachableNode = client.ErrUnreachableNode
)
