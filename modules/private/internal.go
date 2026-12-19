// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gitea.dev/modules/httplib"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/proxyprotocol"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Response is used for internal request response (for user message and error message)
type Response struct {
	Err     string `json:"err,omitempty"`      // server-side error log message, it won't be exposed to end users
	UserMsg string `json:"user_msg,omitempty"` // meaningful error message for end users, it will be shown in git client's output.
}

func getClientIP() string {
	sshConnEnv := strings.TrimSpace(os.Getenv("SSH_CONNECTION"))
	if len(sshConnEnv) == 0 {
		return "127.0.0.1"
	}
	return strings.Fields(sshConnEnv)[0]
}

func dialContextInternalAPI(ctx context.Context, network, address string) (conn net.Conn, err error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	if setting.Protocol == setting.HTTPUnix {
		conn, err = d.DialContext(ctx, "unix", setting.HTTPAddr)
	} else {
		conn, err = d.DialContext(ctx, network, address)
	}
	if err != nil {
		return nil, err
	}
	if setting.LocalUseProxyProtocol {
		if err = proxyprotocol.WriteLocalHeader(conn); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

// unspecified IPs dial the local host too, other targets are network hops that must be verified to protect INTERNAL_TOKEN
func internalAPIConnectionIsLocal(protocol setting.Scheme, localURL string) bool {
	if protocol == setting.HTTPUnix {
		return true
	}
	u, err := url.Parse(localURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func internalAPITLSConfig(protocol setting.Scheme, localURL, domain string) *tls.Config {
	if internalAPIConnectionIsLocal(protocol, localURL) {
		// the ACME listener selects its certificate by SNI, so send the public domain instead of the local host
		return &tls.Config{InsecureSkipVerify: true, ServerName: domain}
	}
	return &tls.Config{}
}

// localURLHostKind names the LOCAL_ROOT_URL host by its shape, apart from internalAPIConnectionIsLocal
func localURLHostKind(protocol setting.Scheme, localURL string) string {
	if protocol == setting.HTTPUnix {
		return "unix"
	}
	u, err := url.Parse(localURL)
	if err != nil {
		return "unparsable"
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return "localhost"
	}
	ip, err := netip.ParseAddr(host)
	switch {
	case err != nil:
		return "name"
	case ip.IsLoopback():
		return "loopback"
	case ip.IsUnspecified():
		return "unspecified"
	}
	return "ip"
}

var internalAPITransport = sync.OnceValue(func() http.RoundTripper {
	tlsConfig := internalAPITLSConfig(setting.Protocol, setting.LocalURL, setting.AppDomain)
	_, span := tracer.Start(context.Background(), "private_api_transport_config", trace.WithAttributes(
		attribute.String("private_api_host_kind", localURLHostKind(setting.Protocol, setting.LocalURL)),
		attribute.String("private_api_protocol", string(setting.Protocol)),
		attribute.Bool("private_api_tls_verify_skipped", tlsConfig.InsecureSkipVerify),
	))
	span.End()
	return &http.Transport{
		DialContext:     dialContextInternalAPI,
		TLSClientConfig: tlsConfig,
	}
})

func NewInternalRequest(ctx context.Context, url, method string) *httplib.ClientRequest {
	if setting.InternalToken == "" {
		log.Fatal(`The INTERNAL_TOKEN setting is missing from the configuration file: %q.
Ensure you are running in the correct environment or set the correct configuration file with -c.`, setting.CustomConf)
	}

	if !strings.HasPrefix(url, setting.LocalURL) {
		log.Fatal("Invalid internal request URL: %q", url)
	}

	req := httplib.NewClientRequest(method, url).
		SetContext(ctx).
		SetTransport(internalAPITransport()).
		Header("X-Real-IP", getClientIP()).
		Header("X-Gitea-Internal-Auth", "Bearer "+setting.InternalToken)
	// lets the server's handler join the trace of the hook or serv process that called it
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	for k, v := range carrier {
		req.Header(k, v)
	}
	return req
}

func newInternalRequestAPI(ctx context.Context, url, method string, body ...any) *httplib.ClientRequest {
	req := NewInternalRequest(ctx, url, method)
	if len(body) == 1 {
		req.Header("Content-Type", "application/json")
		jsonBytes, _ := json.Marshal(body[0])
		req.Body(jsonBytes)
	} else if len(body) > 1 {
		log.Fatal("Too many arguments for newInternalRequestAPI")
	}

	req.SetReadWriteTimeout(60 * time.Second)
	return req
}
