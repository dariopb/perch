package ahphost

// ConnectionCountLocked counts live AHP transports. With channels supplied,
// counts each transport once if it subscribes to any of them. Call under Do.
// Client-reported ActiveClients are presence hints, not transport counts.
func (h *Host) ConnectionCountLocked(channels ...URI) int {
	n := 0
	for c := range h.conns {
		select {
		case <-c.closed:
			continue
		default:
		}
		if len(channels) == 0 {
			n++
			continue
		}
		for _, channel := range channels {
			if _, ok := c.subs[channel]; ok {
				n++
				break
			}
		}
	}
	return n
}
