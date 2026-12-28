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

func (c *Client) EndResourceScan() { c.scanRunning.Store(false) }

func (c *Client) ResourceScanPaused() bool {
	return time.Now().UnixNano() < c.scanUntil.Load()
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
