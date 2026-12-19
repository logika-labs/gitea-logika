// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package lfstransfer

import (
	"context"
	"fmt"
	"net/url"
	"os"

	"gitea.dev/modules/lfstransfer/backend"

	"github.com/charmbracelet/git-lfs-transfer/transfer"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/lfstransfer")

func Main(ctx context.Context, ownerName, repoName, verb, token string) (err error) {
	ctx, span := tracer.Start(ctx, "lfs_transfer_session", trace.WithAttributes(attribute.String("lfs_operation", verb)))
	outcome := "done"
	defer func() {
		if err != nil && outcome == "done" {
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	logger := newLogger()
	backendReqPath := fmt.Sprintf("api/internal/repo/%s/%s.git/info/lfs", url.PathEscape(ownerName), url.PathEscape(repoName))
	giteaBackend, err := backend.New(ctx, backendReqPath, verb, token, logger)
	if err != nil {
		return err
	}

	pktLine := transfer.NewPktline(os.Stdin, os.Stdout, logger)
	for _, cap := range backend.Capabilities {
		if err := pktLine.WritePacketText(cap); err != nil {
			logger.Log("error sending capability due to error:", err)
		}
	}
	if err := pktLine.WriteFlush(); err != nil {
		logger.Log("error flushing capabilities:", err)
	}
	p := transfer.NewProcessor(pktLine, giteaBackend, logger)
	defer logger.Log("done processing commands")
	switch verb {
	case "upload":
		return p.ProcessCommands(transfer.UploadOperation)
	case "download":
		return p.ProcessCommands(transfer.DownloadOperation)
	default:
		outcome = "refused_unknown_operation"
		return fmt.Errorf("unknown operation %q", verb)
	}
}
