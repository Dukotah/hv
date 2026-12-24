package daemon

// EndpointReport is what [InspectEndpoint] found out about a control
// endpoint, for `hv doctor`. It is read-only: inspecting an endpoint never
// creates, chmods, removes or binds anything.
type EndpointReport struct {
	// Addr is the endpoint inspected.
	Addr string `json:"addr"`
	// Exists is true when there is something at Addr: a file at the socket
	// path on Unix, a pipe with that name on Windows. A Unix socket that
	// exists while nothing answers a dial is a stale one, left by a daemon
	// that died; the next daemon start takes it over.
	Exists bool `json:"exists"`
	// Private describes the protection that was checked and found in place,
	// in words ("socket 0600 in a 0700 directory"). Empty when nothing was
	// there to check.
	Private string `json:"private,omitempty"`
	// Problems are the ways the endpoint is less private than hv makes it.
	// Whoever can write to the control channel can type into the user's
	// agents, so any entry here is a real problem, never a style note.
	Problems []string `json:"problems,omitempty"`
}

// InspectEndpoint reports on ep's permissions (Unix) or DACL and owner
// (Windows), without changing anything. Unlike [Transport.Dial] it does not
// refuse; it says what it saw.
func InspectEndpoint(ep Endpoint) EndpointReport { return inspectEndpoint(ep) }
