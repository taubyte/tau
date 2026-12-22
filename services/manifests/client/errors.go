package client

import "errors"

var (
	ErrNoProject     = errors.New("manifests: a pointer with no project addresses nothing")
	ErrNoEnvironment = errors.New("manifests: a pointer with no environment addresses nothing")
	ErrEmptyObject   = errors.New("manifests: an empty compiled project is not a project")
	ErrNotPublished  = errors.New("manifests: nothing is published for this environment")
	ErrNoHost        = errors.New("manifests: nothing answers on this name")
	ErrNoObject      = errors.New("manifests: no such object")
	ErrStaleRevision = errors.New("manifests: a revision that does not move forward")
	ErrSeparator     = errors.New("manifests: a name may not contain the key separator")

	// ErrHostClaimed is a name another project already answers on. First claim
	// wins: otherwise an ordinary deploy could take another project's traffic.
	// Zone ownership is proved elsewhere, before a name is published. It is the
	// answer when the claim is already visible; two claims made at once on two nodes
	// both land, and the earlier one owns the name.
	ErrHostClaimed = errors.New("manifests: another project already answers on this name")

	// ErrMalformedPointer is a pointer row that is present and unreadable, distinct
	// from ErrNotPublished so a broken store is not reported as a 404.
	ErrMalformedPointer = errors.New("manifests: a pointer that cannot be read")

	// ErrNoView is a destination the current revision of a deployment does not list.
	ErrNoView = errors.New("manifests: this deployment holds no view for that destination")

	// ErrNoDestination is a view with no destination name.
	ErrNoDestination = errors.New("manifests: a view with no destination addresses nothing")

	// ErrNoResource is an artifact with no resource.
	ErrNoResource = errors.New("manifests: an artifact with no resource addresses nothing")

	// ErrNoBuild is an artifact that does not name the commit it was built from and
	// the cid it is kept under.
	ErrNoBuild = errors.New("manifests: an artifact names its commit and its cid")

	// ErrNotBuilt is a resource no build of which was published.
	ErrNotBuilt = errors.New("manifests: nothing has built this resource")
)

// Answers is manifests' absences: an answer a reader may cache, rather than a
// failure to look.
type Answers struct{}

func (Answers) Answer(err error) bool {
	return errors.Is(err, ErrNoHost) ||
		errors.Is(err, ErrNotPublished) ||
		errors.Is(err, ErrNoView) ||
		errors.Is(err, ErrNoObject) ||
		errors.Is(err, ErrNotBuilt)
}
