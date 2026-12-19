// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/process"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"github.com/caddyserver/certmagic"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// If HTTP Challenge enabled, needs to be serving on port 80. For TLSALPN needs 443.
// Due to docker port mapping this can't be checked programmatically
// TODO: these are placeholders until we add options for each in settings with appropriate warning
var (
	acmeEnableHTTPChallenge    = true
	acmeEnableTLSALPNChallenge = true
)

func getCARoot(path string) (*x509.CertPool, error) {
	r, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(r)
	if block == nil {
		return nil, fmt.Errorf("no PEM found in the file %s", path)
	}
	caRoot, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	certPool := x509.NewCertPool()
	certPool.AddCert(caRoot)
	return certPool, nil
}

func runACME(listenAddr string, m http.Handler) error {
	tlsConfig, myACME, err := manageACMECertificate()
	if err != nil {
		return err
	}
	return serveACME(listenAddr, m, tlsConfig, myACME)
}

// manageACMECertificate obtains or renews the certificate before serving: one unit of work, apart from the server's life
func manageACMECertificate() (_ *tls.Config, _ *certmagic.ACMEIssuer, err error) {
	_, span := tracer.Start(graceful.GetManager().ShutdownContext(), "web_acme_certificate", trace.WithAttributes(
		attribute.Bool("acme_ca_root_set", setting.AcmeCARoot != ""),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()

	altHTTPPort := 0
	altTLSALPNPort := 0

	if p, err := strconv.Atoi(setting.PortToRedirect); err == nil {
		altHTTPPort = p
	}
	if p, err := strconv.Atoi(setting.HTTPPort); err == nil {
		altTLSALPNPort = p
	}

	// Try to use private CA root if provided, otherwise defaults to system's trust
	var certPool *x509.CertPool
	if setting.AcmeCARoot != "" {
		var err error
		certPool, err = getCARoot(setting.AcmeCARoot)
		if err != nil {
			log.Warn("Failed to parse CA Root certificate, using default CA trust: %v", err)
			span.RecordError(err)
			span.SetAttributes(attribute.Bool("acme_ca_root_fallback", true))
		}
	}
	// FIXME: this path is not right, it uses "AppWorkPath" incorrectly, and writes the data into "AppWorkPath/https"
	// Ideally it should migrate to AppDataPath write to "AppDataPath/https"
	// And one more thing, no idea why we should set the global default variables here
	// But it seems that the current ACME code needs these global variables to make renew work.
	// Otherwise, "renew" will use incorrect storage path
	oldDefaultACME := certmagic.DefaultACME
	certmagic.Default.Storage = &certmagic.FileStorage{Path: setting.AcmeLiveDirectory}
	certmagic.DefaultACME = certmagic.ACMEIssuer{
		// try to use the default values provided by DefaultACME
		CA:        util.IfZero(setting.AcmeURL, oldDefaultACME.CA),
		TestCA:    oldDefaultACME.TestCA,
		Logger:    oldDefaultACME.Logger,
		HTTPProxy: oldDefaultACME.HTTPProxy,

		TrustedRoots:            certPool,
		Email:                   setting.AcmeEmail,
		Agreed:                  setting.AcmeTOS,
		Profile:                 setting.AcmeProfile,
		DisableHTTPChallenge:    !acmeEnableHTTPChallenge,
		DisableTLSALPNChallenge: !acmeEnableTLSALPNChallenge,
		ListenHost:              setting.HTTPAddr,
		AltTLSALPNPort:          altTLSALPNPort,
		AltHTTPPort:             altHTTPPort,
	}

	magic := certmagic.NewDefault()
	myACME := certmagic.NewACMEIssuer(magic, certmagic.DefaultACME)
	magic.Issuers = []certmagic.Issuer{myACME}

	// Obtain certificates or renew them if necessary. ManageSync fails closed on
	// renewal errors even when a still-valid certificate is already on disk, which
	// takes HTTPS down on restart (https://github.com/go-gitea/gitea/issues/38519).
	// Prefer keeping the existing cert and retrying renewals asynchronously.
	ctx := graceful.GetManager().ShutdownContext()
	if err := magic.ManageSync(ctx, []string{setting.AppDomain}); err != nil {
		cert, cacheErr := magic.CacheManagedCertificate(ctx, setting.AppDomain)
		if cacheErr == nil && cert.Leaf != nil {
			span.SetAttributes(attribute.Int64("acme_cached_cert_valid_hours", int64(time.Until(cert.Leaf.NotAfter).Hours())))
		}
		if cacheErr != nil || cert.Expired() {
			return nil, nil, errors.Join(err, cacheErr)
		}
		log.Error("ACME certificate manage failed; continuing with existing certificate: %v", err)
		outcome = "fallback_cached_cert"
		span.RecordError(err)
		span.SetStatus(codes.Error, "ACME certificate manage failed, serving the cached certificate: "+err.Error())
		if err := magic.ManageAsync(ctx, []string{setting.AppDomain}); err != nil {
			log.Error("Failed to start async ACME management: %v", err)
			span.RecordError(err)
		}
	}

	// certmagic only advertises its own ACME challenge protocol, applyTLSSettings appends ours
	return applyTLSSettings(magic.TLSConfig()), myACME, nil
}

func serveACME(listenAddr string, m http.Handler, tlsConfig *tls.Config, myACME *certmagic.ACMEIssuer) error {
	if acmeEnableHTTPChallenge {
		go func() {
			_, _, finished := process.GetManager().AddTypedContext(graceful.GetManager().HammerContext(), "Web: ACME HTTP challenge server", process.SystemProcessType, true)
			defer finished()

			log.Info("Running Let's Encrypt handler on %s", setting.HTTPAddr+":"+setting.PortToRedirect)
			// all traffic coming into HTTP will be redirected to HTTPS automatically (LE HTTP-01 validation happens here)
			err := runHTTP("tcp", net.JoinHostPort(setting.HTTPAddr, setting.PortToRedirect), "Let's Encrypt HTTP Challenge", myACME.HTTPChallengeHandler(http.HandlerFunc(runLetsEncryptFallbackHandler)), setting.RedirectorUseProxyProtocol)
			if err != nil {
				log.Fatal("Failed to start the Let's Encrypt handler on port %s: %v", setting.PortToRedirect, err)
			}
		}()
	}

	return runHTTPSWithTLSConfig("tcp", listenAddr, "Web", tlsConfig, m, setting.UseProxyProtocol, setting.ProxyProtocolTLSBridging)
}

func runLetsEncryptFallbackHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Use HTTPS", http.StatusBadRequest)
		return
	}
	// Remove the trailing slash at the end of setting.AppURL, the request
	// URI always contains a leading slash, which would result in a double
	// slash
	target := strings.TrimSuffix(setting.AppURL, "/") + r.URL.RequestURI()
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}
