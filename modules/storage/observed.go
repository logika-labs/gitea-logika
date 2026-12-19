// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/storage")

// observedStorage logs each object write, read and delete of a backend; the interface carries no context, so each is its own trace
type observedStorage struct {
	ObjectStorage
	name string
	typ  Type
}

func observeStorage(name string, typ Type, s ObjectStorage) ObjectStorage {
	return &observedStorage{ObjectStorage: s, name: name, typ: typ}
}

func (s *observedStorage) attrs(extra ...attribute.KeyValue) trace.SpanStartOption {
	return trace.WithAttributes(append([]attribute.KeyValue{
		attribute.String("storage_name", s.name),
		attribute.String("storage_type", string(s.typ)),
	}, extra...)...)
}

func (s *observedStorage) Save(path string, r io.Reader, size int64) (written int64, err error) {
	_, span := tracer.Start(context.Background(), "storage_object_save", s.attrs(attribute.Int64("storage_size_expected", size)))
	src := &sourceReader{r: r}
	defer func() {
		outcome := outcomeOf(err, "saved")
		// the caller's reader refusing its content (e.g. an LFS size or hash mismatch) is bad input, not a storage fault
		if err != nil && src.err != nil && errors.Is(err, src.err) {
			outcome = "refused_input"
		}
		span.SetAttributes(attribute.Int64("storage_size_written", written), attribute.String("outcome", outcome))
		if outcome != "refused_input" && err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	return s.ObjectStorage.Save(path, src, size)
}

type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

func (s *observedStorage) Open(path string) (obj Object, err error) {
	_, span := tracer.Start(context.Background(), "storage_object_read", s.attrs(attribute.String("storage_op", "open")))
	defer func() { endReadSpan(span, err) }()
	return s.ObjectStorage.Open(path)
}

func (s *observedStorage) Stat(path string) (info os.FileInfo, err error) {
	_, span := tracer.Start(context.Background(), "storage_object_read", s.attrs(attribute.String("storage_op", "stat")))
	defer func() { endReadSpan(span, err) }()
	return s.ObjectStorage.Stat(path)
}

// endReadSpan fails a read that broke; an absent object is the caller's answer to give (a 404), not a fault
func endReadSpan(span trace.Span, err error) {
	span.SetAttributes(attribute.String("outcome", outcomeOf(err, "found")))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func (s *observedStorage) Delete(path string) (err error) {
	ctx, span := tracer.Start(context.Background(), "storage_object_delete", s.attrs())
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcomeOf(err, "deleted")))
		// already gone is what the caller asked for, it decides whether that matters
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	if err = s.ObjectStorage.Delete(path); err != nil {
		return err
	}
	_, statErr := s.ObjectStorage.Stat(path)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		_, checkSpan := tracer.Start(ctx, "storage_object_delete.check_failed")
		checkSpan.RecordError(statErr)
		checkSpan.SetStatus(codes.Error, statErr.Error())
		checkSpan.End()
		return nil
	}
	span.SetAttributes(attribute.Bool("storage_object_exists_after", statErr == nil))
	return nil
}

func outcomeOf(err error, ok string) string {
	switch {
	case err == nil:
		return ok
	case errors.Is(err, fs.ErrNotExist):
		return "not_found"
	default:
		return "failed"
	}
}
