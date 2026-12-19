// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package globallock

import (
	"context"
	"sync"
	"sync/atomic"

	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/globallock")

var (
	defaultLocker atomic.Pointer[Locker]
	defaultMutex  sync.Mutex
)

func initDefaultLocker() Locker {
	switch setting.GlobalLock.ServiceType {
	case "redis":
		return NewRedisLocker(setting.GlobalLock.ServiceConnStr)
	default: // "memory"
		return NewMemoryLocker()
	}
}

// DefaultLocker returns the default locker.
func DefaultLocker() Locker {
	ptr := defaultLocker.Load()
	if ptr == nil {
		defaultMutex.Lock()
		ptr = defaultLocker.Load()
		if ptr == nil {
			ptr = new(initDefaultLocker())
			defaultLocker.Store(ptr)
		}
		defaultMutex.Unlock()
		ptr = defaultLocker.Load()
	}
	return *ptr
}

// Lock tries to acquire a lock for the given key, it uses the default locker.
// Read the documentation of Locker.Lock for more information about the behavior.
func Lock(ctx context.Context, key string) (release ReleaseFunc, err error) {
	outcome := "acquired"
	_, span := tracer.Start(ctx, "globallock_acquire", trace.WithAttributes(
		attribute.String("globallock_key", key),
		attribute.String("globallock_mode", "wait"),
		attribute.String("globallock_backend", util.Iif(setting.GlobalLock.ServiceType == "redis", "redis", "memory")),
	))
	defer func() { endAcquireSpan(span, outcome, err) }()
	release, err = DefaultLocker().Lock(ctx, key)
	if err != nil {
		outcome = "failed"
	}
	return release, err
}

// TryLock tries to acquire a lock for the given key, it uses the default locker.
// Read the documentation of Locker.TryLock for more information about the behavior.
func TryLock(ctx context.Context, key string) (ok bool, release ReleaseFunc, err error) {
	outcome := "acquired"
	_, span := tracer.Start(ctx, "globallock_acquire", trace.WithAttributes(
		attribute.String("globallock_key", key),
		attribute.String("globallock_mode", "try"),
		attribute.String("globallock_backend", util.Iif(setting.GlobalLock.ServiceType == "redis", "redis", "memory")),
	))
	defer func() { endAcquireSpan(span, outcome, err) }()
	ok, release, err = DefaultLocker().TryLock(ctx, key)
	switch {
	case err != nil:
		outcome = "failed"
	case !ok:
		outcome = "taken"
	}
	return ok, release, err
}

func endAcquireSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// LockAndDo tries to acquire a lock for the given key and then calls the given function.
// It uses the default locker, and it will return an error if failed to acquire the lock.
func LockAndDo(ctx context.Context, key string, f func(context.Context) error) error {
	release, err := Lock(ctx, key)
	if err != nil {
		return err
	}
	defer release()

	return f(ctx)
}

// TryLockAndDo tries to acquire a lock for the given key and then calls the given function.
// It uses the default locker, and it will return false if failed to acquire the lock.
func TryLockAndDo(ctx context.Context, key string, f func(context.Context) error) (bool, error) {
	ok, release, err := TryLock(ctx, key)
	if err != nil {
		return false, err
	}
	defer release()

	if !ok {
		return false, nil
	}

	return true, f(ctx)
}
