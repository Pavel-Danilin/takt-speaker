package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	_ "golang.org/x/crypto/x509roots/fallback"
	"golang.org/x/net/proxy"
)

// NewSplitRoutingDialer returns a net.DialContext function that bypasses proxy
// for LAN, localhost, *.local, and *.yandex.{net,ru}, while routing external AI
// traffic through SOCKS5 or HTTP CONNECT when proxyRaw is set.
func NewSplitRoutingDialer(proxyRaw string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	base := &net.Dialer{Timeout: 6 * time.Second, KeepAlive: 25 * time.Second}
	pStr := strings.TrimSpace(proxyRaw)
	if pStr == "" {
		return base.DialContext
	}
	u, err := url.Parse(pStr)
	if err != nil || u.Host == "" {
		return base.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if ShouldBypassProxy(addr) {
			return base.DialContext(ctx, network, addr)
		}
		switch strings.ToLower(u.Scheme) {
		case "socks5", "socks5h":
			var auth *proxy.Auth
			if u.User != nil {
				pw, _ := u.User.Password()
				auth = &proxy.Auth{User: u.User.Username(), Password: pw}
			}
			d, err := proxy.SOCKS5("tcp", u.Host, auth, base)
			if err != nil {
				return nil, err
			}
			if cd, ok := d.(proxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, addr)
			}
			return d.Dial(network, addr)
		case "http", "https":
			return dialHTTPConnect(ctx, base, u, addr)
		default:
			return base.DialContext(ctx, network, addr)
		}
	}
}

func dialHTTPConnect(ctx context.Context, base *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	conn, err := base.DialContext(ctx, "tcp", proxyURL.Host)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(proxyURL.Scheme, "https") {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: proxyURL.Hostname()})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = tlsConn
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr)
	if proxyURL.User != nil {
		pw, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + pw))
		req += "Proxy-Authorization: Basic " + cred + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !strings.Contains(line, " 200 ") {
		_ = conn.Close()
		return nil, errors.New("proxy CONNECT failed: " + strings.TrimSpace(line))
	}
	for {
		hdr, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if hdr == "\r\n" || hdr == "\n" {
			break
		}
	}
	return conn, nil
}

// NewSplitHTTPClient returns an http.Client using split-routing.
func NewSplitHTTPClient(proxyRaw string, timeout time.Duration) *http.Client {
	dial := NewSplitRoutingDialer(proxyRaw)
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:         dial,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        16,
			IdleConnTimeout:     60 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
}
