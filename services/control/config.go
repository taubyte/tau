package control

import (
	"fmt"
	"time"
)

// Defaults, each a Config field set through New, never a shared package global.
const (
	// DefaultCallTimeout bounds one call out of this process, so a silent service
	// costs bounded memory on internet-facing connections.
	DefaultCallTimeout = 30 * time.Second
)

// The two limits on what reaches the cloud through control. Defaults, so an
// unconfigured Config is limited.
var (
	// DefaultCallerRate is one credential's share: about one call a second, with a
	// minute of burst.
	DefaultCallerRate = Rate{PerMinute: 60, Burst: 60}
	// DefaultNodeRate is the ceiling on one node, the bound that holds since a new
	// bearer token gets a fresh bucket of its own.
	DefaultNodeRate = Rate{PerMinute: 600, Burst: 600}
)

// Rate is a token bucket: Burst calls may arrive at once, and it refills at
// PerMinute calls a minute.
type Rate struct {
	PerMinute int `yaml:"perMinute"`
	Burst     int `yaml:"burst"`
}

// Config is what an operator declared under the node's `control:`.
type Config struct {
	// Origins are the browser origins (scheme://host[:port]) whose pages may call
	// control: the cloud's consoles. No cookie is ever accepted.
	Origins []string `yaml:"origins,omitempty"`

	// CallTimeout bounds one call out of this process. Zero means
	// DefaultCallTimeout.
	CallTimeout time.Duration `yaml:"callTimeout"`

	// CallerRate limits one credential, NodeRate every call this node takes. A zero
	// Rate means its default.
	CallerRate Rate `yaml:"callerRate"`
	NodeRate   Rate `yaml:"nodeRate"`
}

func (c Config) withDefaults() (Config, error) {
	if c.CallTimeout < 0 {
		return c, fmt.Errorf("control: callTimeout must not be negative, got %s", c.CallTimeout)
	}
	if c.CallTimeout == 0 {
		c.CallTimeout = DefaultCallTimeout
	}
	var err error
	if c.CallerRate, err = c.CallerRate.or(DefaultCallerRate, "callerRate"); err != nil {
		return c, err
	}
	if c.NodeRate, err = c.NodeRate.or(DefaultNodeRate, "nodeRate"); err != nil {
		return c, err
	}
	return c, nil
}

func (r Rate) or(def Rate, name string) (Rate, error) {
	if r.PerMinute < 0 || r.Burst < 0 {
		return r, fmt.Errorf("control: %s must not be negative, got %d a minute with a burst of %d", name, r.PerMinute, r.Burst)
	}
	if r == (Rate{}) {
		return def, nil
	}
	if r.PerMinute == 0 {
		return r, fmt.Errorf("control: %s has a burst of %d and never refills", name, r.Burst)
	}
	if r.Burst == 0 {
		r.Burst = r.PerMinute
	}
	return r, nil
}
