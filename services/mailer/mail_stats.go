// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package mailer

import (
	"context"
	"strings"

	sender_service "gitea.dev/services/mailer/sender"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/mailer")

// mailStats counts, for one mail_compose span, each candidate recipient by where it ended
type mailStats struct {
	outcome       string
	err           error
	candidates    int64
	accepted      int64
	messages      int64
	notMailable   int64
	preference    int64
	duplicate     int64
	muted         int64
	unwatched     int64
	doer          int64
	noAccess      int64
	emptySubjects int64
	emptyBodies   int64

	// why a visited user was left out, and whether a left-out user was mailed anyway
	reasons     map[int64]string
	doerID      int64
	doerMailed  bool
	mutedMailed int64
	// users mailed although their mail preference is disabled
	disabledMailed int64

	imagesFound, imagesEmbedded, imagesSkipped int64
	embedEstimateBytes, embedMaxBytes          int64
}

func (s *mailStats) markReason(reason string, ids ...int64) {
	for _, id := range ids {
		if _, ok := s.reasons[id]; !ok {
			s.reasons[id] = reason
		}
	}
}

func (s *mailStats) skipVisited(id int64) {
	switch s.reasons[id] {
	case "muted":
		s.muted++
	case "doer":
		s.doer++
	case "unwatched":
		s.unwatched++
	default:
		s.duplicate++
	}
}

func (s *mailStats) accept(id int64) {
	s.accepted++
	if s.doerID != 0 && id == s.doerID {
		s.doerMailed = true
	}
	if s.reasons[id] == "muted" {
		s.mutedMailed++
	}
}

type mailStatsKey struct{}

// mailStatsFrom returns the stats a caller put in ctx, or a throwaway one
func mailStatsFrom(ctx context.Context) *mailStats {
	if s, ok := ctx.Value(mailStatsKey{}).(*mailStats); ok {
		return s
	}
	return newMailStats()
}

func newMailStats() *mailStats {
	return &mailStats{outcome: "failed"}
}

// finish keeps a skip outcome set on the way, else marks the run composed or failed by err
func (s *mailStats) finish(err error) {
	if strings.HasPrefix(s.outcome, "refused_") || strings.HasPrefix(s.outcome, "skipped_") {
		return
	}
	s.err = err
	if err == nil {
		s.outcome = "composed"
	}
}

func (s *mailStats) queued(msgs []*sender_service.Message) {
	for _, msg := range msgs {
		s.messages++
		if msg.Subject == "" {
			s.emptySubjects++
		}
		if msg.Body == "" {
			s.emptyBodies++
		}
	}
}

func (s *mailStats) end(span trace.Span) {
	span.SetAttributes(
		attribute.String("outcome", s.outcome),
		attribute.Int64("mail_candidates", s.candidates),
		attribute.Int64("mail_recipients_accepted", s.accepted),
		attribute.Int64("mail_messages", s.messages),
		attribute.Int64("mail_skipped_not_mailable", s.notMailable),
		attribute.Int64("mail_skipped_preference", s.preference),
		attribute.Int64("mail_skipped_duplicate", s.duplicate),
		attribute.Int64("mail_skipped_muted", s.muted),
		attribute.Int64("mail_skipped_unwatched", s.unwatched),
		attribute.Int64("mail_skipped_doer", s.doer),
		attribute.Int64("mail_skipped_no_access", s.noAccess),
		attribute.Int64("mail_empty_subjects", s.emptySubjects),
		attribute.Int64("mail_empty_bodies", s.emptyBodies),
		attribute.Int64("mail_images_found", s.imagesFound),
		attribute.Int64("mail_images_embedded", s.imagesEmbedded),
		attribute.Int64("mail_images_skipped", s.imagesSkipped),
	)
	if s.embedMaxBytes > 0 {
		span.SetAttributes(attribute.Int64("mail_embed_bytes", s.embedEstimateBytes), attribute.Int64("mail_embed_max_bytes", s.embedMaxBytes))
	}
	if s.err != nil {
		span.RecordError(s.err)
		span.SetStatus(codes.Error, s.err.Error())
	}
	span.End()
}
