//go:build windows

package winsys

import (
	"errors"

	"golang.org/x/sys/windows"
)

var (
	moddnsapi                 = windows.NewLazySystemDLL("dnsapi.dll")
	procDnsFlushResolverCache = moddnsapi.NewProc("DnsFlushResolverCache")
)

// FlushDNSCache empties the Windows DNS client cache (ipconfig /flushdns),
// so names are asked on the network again: at the start of acceleration a
// soft router's Fake-IP answers are dropped, and at the end the answers
// given while accelerating.
func FlushDNSCache() error {
	if err := procDnsFlushResolverCache.Find(); err != nil {
		return err
	}
	if r, _, err := procDnsFlushResolverCache.Call(); r == 0 {
		if err != nil && !errors.Is(err, windows.ERROR_SUCCESS) {
			return err
		}
		return errors.New("DnsFlushResolverCache 失败")
	}
	return nil
}
