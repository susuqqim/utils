package monitor

import (
	"golang.org/x/sys/windows/registry"
	"net/url"
)

func systemProxy() *url.URL {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer key.Close()
	on, _, _ := key.GetIntegerValue("ProxyEnable")
	if on == 0 {
		return nil
	}
	value, _, _ := key.GetStringValue("ProxyServer")
	return loopbackProxy(value)
}
