// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package templates

import (
	"context"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	texttemplate "text/template"

	"gitea.dev/modules/graceful"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/templates")

type pageRenderer struct {
	tmplRenderer *tmplRender
}

func (r *pageRenderer) funcMap(ctx context.Context) template.FuncMap {
	pageFuncMap := newFuncMapWebPage()
	pageFuncMap["ctx"] = func() any { return ctx }
	return pageFuncMap
}

func (r *pageRenderer) funcMapDummy() template.FuncMap {
	dummyFuncMap := newFuncMapWebPage()
	dummyFuncMap["ctx"] = func() any { return nil } // for template compilation only, no context available
	return dummyFuncMap
}

func (r *pageRenderer) TemplateLookup(tmpl string, templateCtx context.Context) (TemplateExecutor, error) { //nolint:revive // we don't use ctx, only pass it to the template executor
	tmpls := r.tmplRenderer.Templates()
	if tmpls == nil {
		return nil, fmt.Errorf("no templates defined for %s", tmpl)
	}
	return tmpls.Executor(tmpl, r.funcMap(templateCtx))
}

func (r *pageRenderer) HTML(w io.Writer, status int, tplName TplName, data any, templateCtx context.Context) (err error) { //nolint:revive // we don't use ctx, only pass it to the template executor
	name := string(tplName)
	spanParent := templateCtx
	if spanParent == nil {
		spanParent = context.Background()
	}
	_, span := tracer.Start(spanParent, "template_render", trace.WithAttributes(
		attribute.String("template_name", name),
		attribute.Int64("http_status", int64(status)),
	))
	counted := &countingWriter{w: w}
	defer func() {
		span.SetAttributes(attribute.Int64("template_bytes_written", counted.n))
		switch {
		case err == nil:
			span.SetAttributes(attribute.String("outcome", "rendered"))
		case httplib.IsClientOrNetworkError(spanParent, err):
			span.SetAttributes(attribute.String("outcome", "client_gone"))
		default:
			span.SetAttributes(attribute.String("outcome", "failed"))
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	if respWriter, ok := w.(http.ResponseWriter); ok {
		if respWriter.Header().Get("Content-Type") == "" {
			respWriter.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		respWriter.WriteHeader(status)
	}
	t, err := r.TemplateLookup(name, templateCtx)
	if err != nil {
		return texttemplate.ExecError{Name: name, Err: err}
	}
	return t.Execute(counted, data)
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

var PageRenderer = sync.OnceValue(func() *pageRenderer {
	rendererType := util.Iif(setting.IsProd, "static", "auto-reloading")
	log.Debug("Creating %s HTML Renderer", rendererType)

	assetFS := AssetFS()
	tr := &tmplRender{
		collectTemplateNames: func() ([]string, error) {
			names, err := assetFS.ListAllFiles(".", true)
			if err != nil {
				return nil, err
			}
			names = slices.DeleteFunc(names, func(file string) bool {
				return strings.HasPrefix(file, "mail/") || !strings.HasSuffix(file, ".tmpl")
			})
			for i, file := range names {
				names[i] = strings.TrimSuffix(file, ".tmpl")
			}
			return names, nil
		},
		readTemplateContent: func(name string) ([]byte, error) {
			return assetFS.ReadFile(name + ".tmpl")
		},
	}

	pr := &pageRenderer{tmplRenderer: tr}
	if err := tr.recompileTemplates(pr.funcMapDummy()); err != nil {
		processStartupTemplateError(err)
	}

	if !setting.IsProd {
		go AssetFS().WatchLocalChanges(graceful.GetManager().ShutdownContext(), func() {
			if err := tr.recompileTemplates(pr.funcMapDummy()); err != nil {
				log.Error("Template error: %v\n%s", err, log.Stack(2))
			}
		})
	}
	return pr
})

func PageRendererReload() error {
	return PageRenderer().tmplRenderer.recompileTemplates(PageRenderer().funcMapDummy())
}
