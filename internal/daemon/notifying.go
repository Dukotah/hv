package daemon

// NotifyingClient reports whether any handshaken connection said it notifies
// the user itself (see [HelloRequest.Notifies]): while one is connected, a
// daemon that notifies on its own leaves it to that client.
func (s *Server) NotifyingClient() bool {
	for _, c := range s.Conns() {
		if h := c.Hello(); h != nil && h.Notifies {
			return true
		}
	}
	return false
}
