package upstream

import "time"

// Only one maintenance scan runs at a time. Explicit revocation stops both
// scan sources. Manual sign-in and the passive monitor remain available.
func (c *Client) BeginResourceScan() bool {
	if !c.scanRunning.CompareAndSwap(false, true) {
		return false
	}
	if c.ResourceScanPaused() {
		c.EndResourceScan()
		return false
	}
	return true
}

// BeginManualResourceScan enforces concurrency mutex for an explicit user-triggered
// balance refresh in the panel without being blocked by an earlier background pause.
func (c *Client) BeginManualResourceScan() bool {
	return c.scanRunning.CompareAndSwap(false, true)
}

func (c *Client) EndResourceScan() { c.scanRunning.Store(false) }

func (c *Client) ResourceScanPaused() bool {
	return time.Now().UnixNano() < c.scanUntil.Load()
}

// ClearResourceScanPause lifts any revocation-triggered background scan pause
// after an account is re-authenticated or imported in the panel.
func (c *Client) ClearResourceScanPause() {
	c.scanUntil.Store(0)
}

func (c *Client) PauseResourceScans(uid, source string) {
	d := c.ResourceScanPause
	if d <= 0 {
		d = 15 * time.Minute
	}
	c.scanUntil.Store(time.Now().Add(d).UnixNano())
	if c.OnAuthEvent != nil {
		c.OnAuthEvent(uid, source+"确认会话撤销，已暂停批量同步 "+d.String(), "")
	}
}
