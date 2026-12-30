package main

import (
	"net"
	"strings"
)

var privateCIDRs []*net.IPNet

func init() {
	for _, cidr := range []string{
		"127.0.0.0/8",
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"::1/128",
	} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			privateCIDRs = append(privateCIDRs, n)
		}
	}
}

// ShouldBypassProxy enforces split-routing: LAN, Yandex Music and local radio always go direct.
func ShouldBypassProxy(hostOrAddr string) bool {
	h := strings.TrimSpace(strings.ToLower(hostOrAddr))
	if h == "" {
		return true
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.Trim(h, "[]")
	if h == "localhost" || strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".yandex.net") || strings.HasSuffix(h, ".yandex.ru") ||
		strings.HasSuffix(h, ".ru") ||
		h == "yandex.net" || h == "yandex.ru" ||
		h == "translate.google.com" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		for _, n := range privateCIDRs {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}
