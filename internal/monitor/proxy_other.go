//go:build !windows

package monitor

import "net/url"

func systemProxy() *url.URL { return nil }
