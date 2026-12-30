package secevents_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"azugo.io/azugo"
	"github.com/go-quicktest/qt"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/gmb-lib/go-platform-kit/broker"
	"github.com/gmb-lib/go-sec-events/secevents"
)

// jsonLogger writes JSON lines into the returned buffer, so a test reads what a log
// pipeline would read and not the Go values handed to the logger.
func jsonLogger() (*zap.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())

	return zap.New(zapcore.NewCore(enc, zapcore.AddSync(buf), zapcore.InfoLevel)), buf
}

// securityLine returns the one security_event line in buf.
func securityLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()

	var found []map[string]any

	for _, raw := range bytes.Split(buf.Bytes(), []byte("\n")) {
		if len(raw) == 0 {
			continue
		}

		line := map[string]any{}
		qt.Assert(t, qt.IsNil(json.Unmarshal(raw, &line)))

		if line["msg"] == "security_event" {
			found = append(found, line)
		}
	}

	qt.Assert(t, qt.HasLen(found, 1))

	return found[0]
}

// requestLine runs emit inside a request and returns the line the log sink wrote.
func requestLine(t *testing.T, emit func(ctx *azugo.Context, em *secevents.Emitter) error) map[string]any {
	t.Helper()

	var emitErr error

	app := azugo.NewTestApp()
	app.Get("/line", func(ctx *azugo.Context) {
		emitErr = emit(ctx, secevents.NewEmitter(secevents.NewLogSink()))
		ctx.StatusCode(fasthttp.StatusNoContent)
	})
	app.Start(t)

	defer app.Stop()

	log, buf := jsonLogger()
	qt.Assert(t, qt.IsNil(app.ReplaceLogger(log)))

	resp, err := app.TestClient().Get("/line")
	qt.Assert(t, qt.IsNil(err))
	fasthttp.ReleaseResponse(resp)
	qt.Assert(t, qt.IsNil(emitErr))

	return securityLine(t, buf)
}

func attributes(t *testing.T, line map[string]any) map[string]any {
	t.Helper()

	attrs, ok := line["attributes"].(map[string]any)
	qt.Assert(t, qt.IsTrue(ok), qt.Commentf("line has no attributes: %v", line))

	return attrs
}

func TestSigningEgressCall_KeyReferenceReachesTheLogLine(t *testing.T) {
	line := requestLine(t, func(ctx *azugo.Context, em *secevents.Emitter) error {
		return em.SigningEgressCall(ctx, secevents.SigningEgress{
			Target:    "signing.example",
			APIKeyRef: "kv/signing/key-7",
		})
	})

	attrs := attributes(t, line)
	qt.Check(t, qt.Equals(attrs["signing_key_ref"], any("kv/signing/key-7")))
	qt.Check(t, qt.Equals(attrs[secevents.AttrAPIKeyRef], any("kv/signing/key-7")))
	qt.Check(t, qt.Equals(attrs[secevents.AttrTarget], any("signing.example")))
}

func TestSigningEgressCall_EmptyKeyReferenceAddsNoMember(t *testing.T) {
	line := requestLine(t, func(ctx *azugo.Context, em *secevents.Emitter) error {
		return em.SigningEgressCall(ctx, secevents.SigningEgress{Target: "signing.example"})
	})

	attrs := attributes(t, line)
	_, present := attrs[secevents.AttrAPIKeyRef]
	qt.Check(t, qt.IsFalse(present), qt.Commentf("attributes: %v", attrs))
	qt.Check(t, qt.Equals(attrs[secevents.AttrTarget], any("signing.example")))
}

// The new member name does not open the door to the credentials themselves.
func TestEmit_CredentialMembersStayOutOfTheLogLine(t *testing.T) {
	line := requestLine(t, func(ctx *azugo.Context, em *secevents.Emitter) error {
		return em.Emit(ctx, &broker.Envelope{
			EventType: secevents.EventSigningEgress,
			Outcome:   broker.OutcomeSuccess,
			Attributes: map[string]any{
				"api_key":             "invented-key",
				"token":               "invented-token",
				secevents.AttrKeyRef:  "kv/one",
				secevents.AttrTarget:  "signing.example",
				"signing_api_key_ref": "kv/two",
			},
		})
	})

	attrs := attributes(t, line)
	for _, gone := range []string{"api_key", "token", "signing_api_key_ref"} {
		_, present := attrs[gone]
		qt.Check(t, qt.IsFalse(present), qt.Commentf("attribute %q must be stripped", gone))
	}

	qt.Check(t, qt.Equals(attrs[secevents.AttrKeyRef], any("kv/one")))
	qt.Check(t, qt.Equals(attrs[secevents.AttrTarget], any("signing.example")))
}

func TestLogSink_SeverityAsTextOrAsSeverity(t *testing.T) {
	type named string

	cases := []struct {
		name     string
		value    any
		severity secevents.Severity
		level    string
	}{
		{"text high", "high", secevents.SeverityHigh, "error"},
		{"Severity high", secevents.SeverityHigh, secevents.SeverityHigh, "error"},
		{"text critical", "critical", secevents.SeverityCritical, "error"},
		{"Severity critical", secevents.SeverityCritical, secevents.SeverityCritical, "error"},
		{"text warning", "warning", secevents.SeverityWarning, "warn"},
		{"Severity warning", secevents.SeverityWarning, secevents.SeverityWarning, "warn"},
		{"Severity info", secevents.SeverityInfo, secevents.SeverityInfo, "info"},
		{"empty text", "", secevents.SeverityInfo, "info"},
		{"empty Severity", secevents.Severity(""), secevents.SeverityInfo, "info"},
		{"another text type", named("high"), secevents.SeverityInfo, "info"},
		{"number", 3, secevents.SeverityInfo, "info"},
		{"nil", nil, secevents.SeverityInfo, "info"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			log, buf := jsonLogger()
			em := secevents.NewEmitter(secevents.NewLogSinkFor(log))

			ev := sweepEvent()
			ev.Attributes = map[string]any{secevents.AttrSeverity: c.value}

			qt.Assert(t, qt.IsNil(em.EmitBackground(context.Background(), ev)))

			line := securityLine(t, buf)
			qt.Check(t, qt.Equals(line[secevents.AttrSeverity], any(string(c.severity))))
			qt.Check(t, qt.Equals(line["level"], any(c.level)))
		})
	}
}
