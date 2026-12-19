// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"context"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/setting")

// deprecatedOptionsFound lists each deprecated option present in the config, as "[section].KEY"
var deprecatedOptionsFound []string

// rawConfigValue reads a key as the operator wrote it, without creating it: the loaders' MustXxx write their defaults back
func rawConfigValue(cfg ConfigProvider, section, key string) string {
	sec, err := cfg.GetSection(section)
	if err != nil {
		return ""
	}
	return ConfigSectionKeyString(sec, key)
}

func secretSource(cfg ConfigProvider, uriKey, verbatimKey string) string {
	switch {
	case rawConfigValue(cfg, "security", uriKey) != "":
		return "file"
	case rawConfigValue(cfg, "security", verbatimKey) != "":
		return "verbatim"
	}
	return "default"
}

func startConfigLoad(cfg ConfigProvider) func(err error) {
	runModeConfigured := os.Getenv("GITEA_RUN_MODE")
	if runModeConfigured == "" {
		runModeConfigured = rawConfigValue(cfg, "", "RUN_MODE")
	}
	_, span := tracer.Start(context.Background(), "config_load", trace.WithAttributes(
		attribute.Bool("config_loaded_from_empty", cfg.IsLoadedFromEmpty()),
		attribute.String("run_mode_configured", runModeConfigured),
		attribute.String("secret_key_source", secretSource(cfg, "SECRET_KEY_URI", "SECRET_KEY")),
		attribute.String("password_hash_algo_configured", rawConfigValue(cfg, "security", "PASSWORD_HASH_ALGO")),
		attribute.String("two_factor_auth_configured", rawConfigValue(cfg, "security", "TWO_FACTOR_AUTH")),
		attribute.String("egress_mode_configured", strings.TrimSpace(rawConfigValue(cfg, "security", "EGRESS_MODE"))),
	))
	deprecatedBefore, problemsBefore := len(deprecatedOptionsFound), len(StartupProblems)
	return func(err error) {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(
			attribute.Bool("config_install_lock", InstallLock),
			attribute.String("run_mode", RunMode),
			attribute.Int64("secret_key_length", int64(len(SecretKey))),
			attribute.Int64("internal_token_length", int64(len(InternalToken))),
			attribute.String("password_hash_algo", PasswordHashAlgo),
			attribute.Bool("two_factor_enforced", TwoFactorAuthEnforced),
			attribute.String("egress_mode", Security.EgressMode),
			attribute.StringSlice("deprecated_options", deprecatedOptionsFound[deprecatedBefore:]),
			attribute.Int64("startup_problems_added", int64(len(StartupProblems)-problemsBefore)),
		)
		span.End()
	}
}

func startConfigLoadServices(cfg ConfigProvider) func() {
	_, span := tracer.Start(context.Background(), "config_load_services", trace.WithAttributes(
		attribute.String("cookie_secure_configured", rawConfigValue(cfg, "session", "COOKIE_SECURE")),
		attribute.String("app_url_scheme", strings.ToLower(strings.SplitN(AppURL, "://", 2)[0])),
	))
	deprecatedBefore, problemsBefore := len(deprecatedOptionsFound), len(StartupProblems)
	return func() {
		span.SetAttributes(
			attribute.Bool("cookie_secure", SessionConfig.Secure),
			attribute.StringSlice("deprecated_options", deprecatedOptionsFound[deprecatedBefore:]),
			attribute.Int64("startup_problems_added", int64(len(StartupProblems)-problemsBefore)),
		)
		span.End()
	}
}
