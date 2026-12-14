package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"

	"github.com/duanzhenyu/cpa-codex-weight-balancer/internal/codex"
)

// handleUsage records the quota an upstream Codex response reported, sparing
// that credential a probe on the next cycle, and counts the request toward its
// error rate. It writes nothing: quota is priced only during a cycle, and
// error outcomes are folded only on a tick.
//
// Anything it cannot use is dropped rather than reported. The host fuses a
// plugin that fails on this hook, and there is no failure here worth losing
// the whole plugin over — every provider's records arrive on it.
func handleUsage(request []byte) ([]byte, error) {
	var record pluginapi.UsageRecord
	if len(request) > 0 {
		if err := json.Unmarshal(request, &record); err != nil {
			return nil, fmt.Errorf("decode usage record: %w", err)
		}
	}
	if !strings.EqualFold(strings.TrimSpace(record.Provider), "codex") {
		return okEnvelope(map[string]any{})
	}
	// Rate-limit responses are neither quota readings nor account faults. The
	// host owns availability, and these records must not trigger extra work.
	if record.Failure.StatusCode == http.StatusTooManyRequests {
		return okEnvelope(map[string]any{})
	}
	// Held until the record is filed. Released earlier, a reconfigure can swap
	// the worker in between and the record lands on one nobody drains.
	mu.Lock()
	defer mu.Unlock()
	worker := current
	// The host can deliver a record between shutdown and the next register.
	if worker == nil {
		return okEnvelope(map[string]any{})
	}

	// Failed requests can carry well-formed headers, but only successful
	// requests supply quota readings.
	if record.Failed || record.Failure.StatusCode >= 400 {
		if codex.AccountFault(record.Failure.StatusCode, record.Failure.Body) {
			worker.ctl.NoteOutcome(record.AuthIndex, true, record.RequestedAt)
		}
		return okEnvelope(map[string]any{})
	}

	worker.ctl.NoteOutcome(record.AuthIndex, false, record.RequestedAt)
	worker.ctl.Observe(record.AuthIndex, record.ResponseHeaders, usageObservedAt(record))
	return okEnvelope(map[string]any{})
}

// usageObservedAt is when the response that carried these headers arrived. The
// host dispatches usage records off its own queue, so the clock read in this
// hook can trail the response by however long that queue was backed up — and
// the engine divides the quota drained between two snapshots by exactly this
// interval to report the observed burn rate.
func usageObservedAt(record pluginapi.UsageRecord) time.Time {
	now := time.Now().UTC()
	if record.RequestedAt.IsZero() || record.Latency <= 0 {
		return now
	}
	// Never stamp the future whatever the record claims: Compute rejects a
	// snapshot observed after the cycle that consumes it.
	if completed := record.RequestedAt.Add(record.Latency).UTC(); completed.Before(now) {
		return completed
	}
	return now
}
