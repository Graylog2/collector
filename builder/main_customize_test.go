// Copyright (C)  2026 Graylog, Inc.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the Server Side Public License, version 1,
// as published by MongoDB, Inc.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// Server Side Public License for more details.
//
// You should have received a copy of the Server Side Public License
// along with this program. If not, see
// <http://www.mongodb.com/licensing/server-side-public-license>.
//
// SPDX-License-Identifier: SSPL-1.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/collector/otelcol"
	"go.opentelemetry.io/collector/service/telemetry"
	"go.opentelemetry.io/collector/service/telemetry/otelconftelemetry"
	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The collector, by design, exits with an error on invalid configuration.
// That error is returned through the root command's RunE and printed by
// Cobra — it never passes through the zap logger, and Cobra skips all
// post-run hooks on error, so the own-logs OTLP batch is never flushed.
// Net effect: in exactly the failure case where remote logs matter most
// (onboarding, broken remote config), nothing reaches the Graylog input.
//
// customizeCommand must therefore wrap RunE so that:
//   - a run error is logged through ownLogsCore at Fatal level (making it
//     exportable even when the server sets log_level: fatal), without letting
//     zap's default Fatal behaviour exit the process before the flush,
//   - the own-logs provider is flushed on both success and error exits,
//   - the flush uses a fresh context with a bounded deadline, so a dead OTLP
//     endpoint cannot stall process exit,
//   - the error is returned unchanged so Cobra's stderr printing — and
//     with it the supervisor-captured agent.log — keeps working.
//
// The RunE wrapper only covers the command it wraps, so subcommands (superv)
// are additionally covered by the root's PersistentPostRun. Since a clean
// collector run triggers both, the flush must be idempotent.

// resetOwnLogsState clears the package-level own-logs wiring that
// customizeSettings would normally populate.
func resetOwnLogsState() {
	ownLogsCore = nil
	ownLogsShutdown = nil
}

// newRootCommand builds a stand-in for the otelcol root command: like
// otelcol.NewCommand, it exposes the collector run as RunE on the root.
func newRootCommand(runE func(cmd *cobra.Command, args []string) error) *cobra.Command {
	return &cobra.Command{
		Use:           "graylog-collector-test",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          runE,
	}
}

// shutdownRecorder records calls to the own-logs shutdown/flush function.
type shutdownRecorder struct {
	calls int
	ctx   context.Context
}

func (r *shutdownRecorder) fn(ctx context.Context) {
	r.calls++
	r.ctx = ctx
}

func TestCustomizeCommand_ExportsRunErrorThroughOwnLogs(t *testing.T) {
	defer resetOwnLogsState()

	core, observed := observer.New(zapcore.DebugLevel)
	ownLogsCore = core
	rec := &shutdownRecorder{}
	ownLogsShutdown = rec.fn

	runErr := errors.New("failed to get config: cannot unmarshal the configuration")
	cmd := newRootCommand(func(*cobra.Command, []string) error { return runErr })
	customizeCommand(&otelcol.CollectorSettings{}, cmd)

	err := cmd.Execute()

	if !errors.Is(err, runErr) {
		t.Fatalf("Execute() must return the run error unchanged, got: %v", err)
	}

	// Fatal, not Error: a server-provided log_level of "fatal" would otherwise
	// filter the crash report out. See noopFatalHook in main_customize.go.
	entries := observed.FilterLevelExact(zapcore.FatalLevel).All()
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 fatal-level own-logs entry for the run error, got %d (all entries: %v)",
			len(entries), observed.All())
	}
	rendered := entries[0].Message + " " + fmt.Sprint(entries[0].ContextMap())
	if !strings.Contains(rendered, runErr.Error()) {
		t.Errorf("exported entry must carry the run error text %q, got: %s", runErr.Error(), rendered)
	}

	if rec.calls != 1 {
		t.Errorf("own-logs must be flushed exactly once on error exit, got %d calls", rec.calls)
	}
}

func TestCustomizeCommand_FlushesOwnLogsWithBoundedContextOnSuccess(t *testing.T) {
	defer resetOwnLogsState()

	core, observed := observer.New(zapcore.DebugLevel)
	ownLogsCore = core
	rec := &shutdownRecorder{}
	ownLogsShutdown = rec.fn

	runCalled := false
	cmd := newRootCommand(func(*cobra.Command, []string) error {
		runCalled = true
		return nil
	})
	customizeCommand(&otelcol.CollectorSettings{}, cmd)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() returned unexpected error: %v", err)
	}
	if !runCalled {
		t.Fatal("the original RunE must still be invoked")
	}

	if got := observed.Len(); got != 0 {
		t.Errorf("a clean exit must not log own-logs entries, got %d", got)
	}

	if rec.calls != 1 {
		t.Fatalf("own-logs must be flushed exactly once on success, got %d calls", rec.calls)
	}
	if rec.ctx == nil {
		t.Fatal("flush must receive a context")
	}
	if _, ok := rec.ctx.Deadline(); !ok {
		t.Error("flush context must have a bounded deadline so a dead OTLP endpoint cannot stall process exit")
	}
}

func TestCustomizeCommand_ReturnsRunErrorWhenOwnLogsDisabled(t *testing.T) {
	// Guard: when own-logs is not configured (no own-logs.yaml), the wrapper
	// must be inert — no panic on nil core/shutdown, error passed through.
	resetOwnLogsState()

	runErr := errors.New("failed to get config: boom")
	cmd := newRootCommand(func(*cobra.Command, []string) error { return runErr })
	customizeCommand(&otelcol.CollectorSettings{}, cmd)

	if err := cmd.Execute(); !errors.Is(err, runErr) {
		t.Fatalf("Execute() must return the run error unchanged, got: %v", err)
	}
}

func TestCustomizeCommand_FlushesOwnLogsForSubcommands(t *testing.T) {
	// Cobra runs the root's PersistentPostRun after a subcommand too, but the
	// root's RunE wrapper never fires there. Without the post-run hook, own-logs
	// would never be flushed for `graylog-collector supervisor`.
	defer resetOwnLogsState()

	core, _ := observer.New(zapcore.DebugLevel)
	ownLogsCore = core
	rec := &shutdownRecorder{}
	ownLogsShutdown = rec.fn

	cmd := newRootCommand(func(*cobra.Command, []string) error { return nil })
	sub := &cobra.Command{Use: "sub", RunE: func(*cobra.Command, []string) error { return nil }}
	cmd.AddCommand(sub)
	customizeCommand(&otelcol.CollectorSettings{}, cmd)

	cmd.SetArgs([]string{"sub"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() returned unexpected error: %v", err)
	}

	if rec.calls != 1 {
		t.Fatalf("own-logs must be flushed exactly once after a subcommand run, got %d calls", rec.calls)
	}
	if _, ok := rec.ctx.Deadline(); !ok {
		t.Error("flush context must have a bounded deadline")
	}
}

// The collector service routes errors reported through otel.Handle into its
// logger. The own-logs BatchProcessor reports failed exports that way, so
// those entries must not be teed into own-logs, or every failed export queues
// a new record to export: an endless loop while the endpoint rejects logs.
func TestTeeOwnLogsDropsInternalTelemetryErrors(t *testing.T) {
	origCore, origLogs := observer.New(zapcore.DebugLevel)
	ownCore, ownLogs := observer.New(zapcore.DebugLevel)
	logger := zap.New(origCore, teeOwnLogs(ownCore))

	logger.Error(otelInternalTelemetryErrorMessage, zap.Error(errors.New("export failed")))
	logger.Info("other message")

	if got := len(origLogs.All()); got != 2 {
		t.Fatalf("original core got %d entries, want 2", got)
	}
	own := ownLogs.All()
	if len(own) != 1 || own[0].Message != "other message" {
		t.Fatalf("own-logs core got %v, want only %q", own, "other message")
	}
}

func TestTeeOwnLogsDropsResourceField(t *testing.T) {
	origCore, origLogs := observer.New(zapcore.DebugLevel)
	ownCore, ownLogs := observer.New(zapcore.DebugLevel)
	logger := zap.New(origCore, teeOwnLogs(ownCore)).With(zap.String("resource", "r"))

	logger.Info("msg")

	if _, ok := origLogs.All()[0].ContextMap()["resource"]; !ok {
		t.Error("original core lost the resource field")
	}
	if _, ok := ownLogs.All()[0].ContextMap()["resource"]; ok {
		t.Error("own-logs core got the resource field")
	}
}

// Guards the message filter against an upstream rename: builds the service
// logger the way the collector does and reports an error through otel.Handle.
func TestOtelInternalTelemetryErrorMessageMatchesUpstream(t *testing.T) {
	// CreateLogger replaces the global otel error handler. Restoring the
	// previous one is not possible (it is the global delegate itself), so
	// fall back to logging to stderr, like the otel default.
	t.Cleanup(func() {
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { log.Print(err) }))
	})

	origCore, origLogs := observer.New(zapcore.DebugLevel)
	ownCore, ownLogs := observer.New(zapcore.DebugLevel)

	factory := otelconftelemetry.NewFactory()
	cfg := factory.CreateDefaultConfig()
	res, schemaURL, err := factory.CreateResource(t.Context(), telemetry.Settings{}, cfg)
	if err != nil {
		t.Fatalf("CreateResource: %v", err)
	}
	set := telemetry.LoggerSettings{
		Settings: telemetry.Settings{Resource: &res, SchemaURL: schemaURL},
		BuildZapLogger: func(_ zap.Config, opts ...zap.Option) (*zap.Logger, error) {
			return zap.New(origCore, append(opts, teeOwnLogs(ownCore))...), nil
		},
	}
	_, shutdown, err := factory.CreateLogger(t.Context(), set, cfg)
	if err != nil {
		t.Fatalf("CreateLogger: %v", err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	otel.Handle(errors.New("export failed"))

	orig := origLogs.All()
	if len(orig) != 1 {
		t.Fatalf("original core got %d entries, want 1", len(orig))
	}
	if orig[0].Message != otelInternalTelemetryErrorMessage {
		t.Fatalf("upstream message is %q, want %q: update otelInternalTelemetryErrorMessage",
			orig[0].Message, otelInternalTelemetryErrorMessage)
	}
	if got := ownLogs.Len(); got != 0 {
		t.Fatalf("own-logs core got %d entries, want 0", got)
	}
}
