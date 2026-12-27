// Package controller is the gomobile boundary. The native proxy should
// hold a weak reference to its view and copy callback buffers synchronously.
package controller

// Events receives callbacks without Go locks held. OnVideoAU receives a
// borrowed complete kind-31 packet. Return 0 after copying, 1 for overload,
// or 2 to stop delivery. Unknown results also stop the video stream.
type Events interface {
	OnState(stateJSON string)
	OnVideoConfig(configJSON string, budgetJSON string)
	OnVideoAU(packet []byte) int32
	OnError(code string, message string)
}

// Acquire the strong reference and a drain ticket in one critical section.
// No callback may acquire a ticket after Close fences the client.
func (c *Client) acquire(s *videoSink) Events {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || s != nil && (s != c.sink || s.stopped || !c.foreground) {
		return nil
	}
	c.callbacks++
	return c.events
}

func (c *Client) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.callbacks--
	if c.callbacks == 0 && c.closing {
		close(c.drained)
	}
}

func (c *Client) notify() {
	if e := c.acquire(nil); e != nil {
		defer c.release()
		e.OnState(c.status())
	}
}
