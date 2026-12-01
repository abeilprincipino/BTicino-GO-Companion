//go:build !linux

package wifi

// Interface reports no wireless interface outside Linux.
func Interface() (string, error) { return "", nil }

// Client is a stand-in outside Linux: every request is unsupported.
type Client struct{}

// NewClient returns a client whose requests are unsupported.
func NewClient() *Client { return &Client{} }

// PowerSave is unsupported outside Linux.
func (c *Client) PowerSave(string) (bool, error) { return false, ErrUnsupported }

// SetPowerSave is unsupported outside Linux.
func (c *Client) SetPowerSave(string, bool) error { return ErrUnsupported }
