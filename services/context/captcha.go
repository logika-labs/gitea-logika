// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"fmt"
	"image/color"
	"sync"

	"gitea.dev/modules/cache"
	"gitea.dev/modules/hcaptcha"
	"gitea.dev/modules/log"
	"gitea.dev/modules/mcaptcha"
	"gitea.dev/modules/recaptcha"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/turnstile"
	"gitea.dev/modules/util"

	"gitea.com/go-chi/captcha"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var (
	imageCaptchaOnce sync.Once
	cpt              *captcha.Captcha
)

// GetImageCaptcha returns global image captcha
func GetImageCaptcha() *captcha.Captcha {
	imageCaptchaOnce.Do(func() {
		cpt = captcha.NewCaptcha(captcha.Options{
			SubURL: setting.AppSubURL,
			// Use a color palette with high contrast colors suitable for both light and dark modes
			// These colors provide good visibility and readability in both themes
			ColorPalette: color.Palette{
				color.RGBA{R: 234, G: 67, B: 53, A: 255},  // Bright red
				color.RGBA{R: 66, G: 133, B: 244, A: 255}, // Medium blue
				color.RGBA{R: 52, G: 168, B: 83, A: 255},  // Green
				color.RGBA{R: 251, G: 188, B: 5, A: 255},  // Yellow/gold
				color.RGBA{R: 171, G: 71, B: 188, A: 255}, // Purple
			},
		})
		cpt.Store = cache.GetCache().ChiCache()
	})
	return cpt
}

const (
	gRecaptchaResponseField  = "g-recaptcha-response"
	hCaptchaResponseField    = "h-captcha-response"
	mCaptchaResponseField    = "mcaptcha__token" // this form key is hard-coded in the mcaptcha frontend library
	cfTurnstileResponseField = "cf-turnstile-response"
)

// VerifyCaptcha verifies Captcha data
// No-op if captchas are not enabled
func VerifyCaptcha(ctx *Context, tpl templates.TplName, form any) {
	if !setting.Service.EnableCaptcha {
		return
	}

	_, span := tracer.Start(ctx, "captcha_form_check", trace.WithAttributes(
		attribute.String("captcha_type", setting.Service.CaptchaType),
	))
	outcome := "passed"
	defer func() { endSpanByStatus(span, ctx.Base, outcome) }()

	var valid bool
	var err error
	responseField := ""
	switch setting.Service.CaptchaType {
	case setting.ImageCaptcha:
		valid = GetImageCaptcha().VerifyReq(ctx.Req)
	case setting.ReCaptcha:
		responseField = gRecaptchaResponseField
		valid, err = recaptcha.Verify(ctx, ctx.Req.Form.Get(gRecaptchaResponseField))
	case setting.HCaptcha:
		responseField = hCaptchaResponseField
		valid, err = hcaptcha.Verify(ctx, ctx.Req.Form.Get(hCaptchaResponseField))
	case setting.MCaptcha:
		responseField = mCaptchaResponseField
		valid, err = mcaptcha.Verify(ctx, ctx.Req.Form.Get(mCaptchaResponseField))
	case setting.CfTurnstile:
		responseField = cfTurnstileResponseField
		valid, err = turnstile.Verify(ctx, ctx.Req.Form.Get(cfTurnstileResponseField))
	default:
		err = fmt.Errorf("unknown Captcha Type: %s", setting.Service.CaptchaType)
		span.RecordError(err)
		ctx.ServerError("Unknown Captcha Type", err)
		return
	}
	if responseField != "" {
		span.SetAttributes(attribute.Int64("captcha_response_length", int64(len(ctx.Req.Form.Get(responseField)))))
	}
	if err != nil {
		log.Debug("Captcha Verify failed: %v", err)
		span.RecordError(err)
	}

	if !valid {
		outcome = util.Iif(err != nil, "failed_provider", "refused")
		ctx.Data["Err_Captcha"] = true
		ctx.RenderWithErrDeprecated(ctx.Tr("form.captcha_incorrect"), tpl, form)
	}
}
