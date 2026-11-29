package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/we-meet/work/internal/canonical"
	"github.com/we-meet/work/internal/contentref"
	"github.com/we-meet/work/internal/runflow"
)

const (
	testRunID        = "11111111-1111-4111-8111-111111111111"
	testTaskID       = "22222222-2222-4222-8222-222222222222"
	testOperationID  = "33333333-3333-4333-8333-333333333333"
	testCredentialID = "44444444-4444-4444-8444-444444444444"
	testConfigID     = "55555555-5555-4555-8555-555555555555"
	testInputRef     = "66666666-6666-4666-8666-666666666666"
	testSnapshotHash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testReceiptHash  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	secretMarker     = "fixture-secret-marker-never-echo"
)

func validTestOptions(t *testing.T) ([]string, map[string]string) {
	t.Helper()
	binDir := t.TempDir()
	for _, name := range []string{"work-e2e-seed", "work-provider-setup", "work-reconcile"} {
		require.NoError(t, os.WriteFile(filepath.Join(binDir, executableName(name)), []byte("test command"), 0o755))
	}
	args := []string{
		"-mode", "fixture", "-provider", "deepseek", "-fault", "success",
		"-org", "org_staging", "-actor", "subject_owner", "-model", "fixture-model", "-region", "global",
	}
	env := map[string]string{
		"WORK_DATABASE_URL":                       "postgres://worker@db.invalid/work",
		"WORK_CONTENT_MASTER_KEY":                 strings.Repeat("ab", 32),
		"WORK_CONTENT_DIR":                        filepath.Join(t.TempDir(), "content"),
		"WORK_RUNTIME_VERSION":                    "runtime-e2e",
		"WORK_TEMPORAL_ADDRESS":                   "temporal.invalid:7233",
		"WORK_TEMPORAL_NAMESPACE":                 "work-staging",
		"WORK_TEMPORAL_TASK_QUEUE":                "work-staging-run",
		"WORK_TEMPORAL_WORKFLOW_TYPE":             runflow.WorkflowAdvanceName,
		"WORK_TEMPORAL_CERT":                      filepath.Join(t.TempDir(), "temporal.crt"),
		"WORK_TEMPORAL_KEY":                       filepath.Join(t.TempDir(), "temporal.key"),
		"WORK_TEMPORAL_CA":                        filepath.Join(t.TempDir(), "temporal-ca.crt"),
		"WORK_TEMPORAL_SERVER_NAME":               "temporal-server",
		"WORK_E2E_BIN_DIR":                        binDir,
		"WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS": "1",
	}
	return args, env
}

func enableRealTest(t *testing.T, env map[string]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "provider.key")
	require.NoError(t, os.WriteFile(path, []byte(secretMarker+"\n"), 0o600))
	env["WORK_E2E_ALLOW_REAL"] = "1"
	env["WORK_E2E_SECRET_FILE"] = path
}

func TestParseOptionsRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name     string
		extra    []string
		prepare  func(*testing.T, map[string]string)
		remove   string
		wantCode string
	}{
		{name: "real without opt in", extra: []string{"-mode", "real"}, wantCode: "real_mode_not_allowed"},
		{name: "real without secret", extra: []string{"-mode", "real"}, prepare: func(_ *testing.T, env map[string]string) { env["WORK_E2E_ALLOW_REAL"] = "1" }, wantCode: "real_secret_file_required"},
		{name: "insecure real secret", extra: []string{"-mode", "real"}, prepare: func(t *testing.T, env map[string]string) {
			enableRealTest(t, env)
			if runtime.GOOS == "windows" {
				t.Skip("POSIX mode bits are not enforced on Windows")
			}
			require.NoError(t, os.Chmod(env["WORK_E2E_SECRET_FILE"], 0o644))
		}, wantCode: "real_secret_file_invalid"},
		{name: "production flag", prepare: func(_ *testing.T, env map[string]string) { env["H02_ALLOW_PRODUCTION_SECRET"] = "1" }, wantCode: "production_secret_flag_forbidden"},
		{name: "empty production flag", prepare: func(_ *testing.T, env map[string]string) { env["H02_ALLOW_PRODUCTION_SECRET"] = "" }, wantCode: "production_secret_flag_forbidden"},
		{name: "bad provider", extra: []string{"-provider", "openai"}, wantCode: "invalid_provider"},
		{name: "bad mode", extra: []string{"-mode", "probe"}, wantCode: "invalid_mode"},
		{name: "bad fault", extra: []string{"-fault", "retry"}, wantCode: "invalid_fault"},
		{name: "empty actor", extra: []string{"-actor", ""}, wantCode: "invalid_identity"},
		{name: "identity whitespace", extra: []string{"-org", " org"}, wantCode: "invalid_identity"},
		{name: "empty model", extra: []string{"-model", ""}, wantCode: "invalid_model"},
		{name: "bad region", extra: []string{"-region", "cn/beijing"}, wantCode: "invalid_region"},
		{name: "zero timeout", extra: []string{"-timeout", "0s"}, wantCode: "invalid_timeout"},
		{name: "negative timeout", extra: []string{"-timeout", "-1s"}, wantCode: "invalid_timeout"},
		{name: "excessive timeout", extra: []string{"-timeout", "25h"}, wantCode: "invalid_timeout"},
		{name: "unknown flag", extra: []string{"-secret", secretMarker}, wantCode: "invalid_flags"},
		{name: "positional argument", extra: []string{secretMarker}, wantCode: "invalid_flags"},
		{name: "fixture remote endpoint", extra: []string{"-endpoint", "http://provider.invalid/v1/chat/completions"}, wantCode: "invalid_endpoint"},
		{name: "fixture tls opt in missing", remove: "WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS", wantCode: "fixture_tls_opt_in_required"},
		{name: "fixture plain http", extra: []string{"-endpoint", "http://127.0.0.1:1234/v1/chat/completions"}, wantCode: "invalid_endpoint"},
		{name: "fixture userinfo", extra: []string{"-endpoint", "http://user:key@127.0.0.1:1234/v1/chat/completions"}, wantCode: "invalid_endpoint"},
		{name: "fixture query", extra: []string{"-endpoint", "http://127.0.0.1:1234/v1/chat/completions?key=value"}, wantCode: "invalid_endpoint"},
		{name: "fixture fragment", extra: []string{"-endpoint", "http://127.0.0.1:1234/v1/chat/completions#fragment"}, wantCode: "invalid_endpoint"},
		{name: "real plain http", extra: []string{"-mode", "real", "-endpoint", "http://provider.invalid/v1/chat/completions"}, prepare: enableRealTest, wantCode: "invalid_endpoint"},
		{name: "real userinfo", extra: []string{"-mode", "real", "-endpoint", "https://user:key@provider.invalid/v1/chat/completions"}, prepare: enableRealTest, wantCode: "invalid_endpoint"},
		{name: "real query", extra: []string{"-mode", "real", "-endpoint", "https://provider.invalid/v1/chat/completions?key=value"}, prepare: enableRealTest, wantCode: "invalid_endpoint"},
		{name: "real fragment", extra: []string{"-mode", "real", "-endpoint", "https://provider.invalid/v1/chat/completions#fragment"}, prepare: enableRealTest, wantCode: "invalid_endpoint"},
		{name: "missing bin dir", remove: "WORK_E2E_BIN_DIR", wantCode: "work_e2e_bin_dir_required"},
		{name: "nonexistent bin dir", prepare: func(_ *testing.T, env map[string]string) {
			env["WORK_E2E_BIN_DIR"] = filepath.Join(t.TempDir(), "missing")
		}, wantCode: "work_e2e_bin_dir_invalid"},
		{name: "missing temporal workflow type", remove: "WORK_TEMPORAL_WORKFLOW_TYPE", wantCode: "required_environment_missing"},
		{name: "wrong temporal workflow type", prepare: func(_ *testing.T, env map[string]string) { env["WORK_TEMPORAL_WORKFLOW_TYPE"] = "RunWorkflow" }, wantCode: "temporal_workflow_type_invalid"},
		{name: "invalid content key", prepare: func(_ *testing.T, env map[string]string) { env["WORK_CONTENT_MASTER_KEY"] = "invalid" }, wantCode: "content_master_key_invalid"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			args, env := validTestOptions(t)
			args = append(args, testCase.extra...)
			if testCase.prepare != nil {
				testCase.prepare(t, env)
			}
			if testCase.remove != "" {
				delete(env, testCase.remove)
			}
			_, err := parseOptions(args, env)
			require.Error(t, err)
			require.Equal(t, testCase.wantCode, sanitizeError(err))
			require.NotContains(t, sanitizeError(err), secretMarker)
		})
	}
}

func TestParseOptionsAcceptsValidEndpoints(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		endpoint string
	}{
		{name: "fixture generated", mode: "fixture"},
		{name: "fixture localhost https", mode: "fixture", endpoint: "https://localhost:1234/v1/chat/completions"},
		{name: "fixture ipv6", mode: "fixture", endpoint: "https://[::1]:1234/v1/chat/completions"},
		{name: "real default", mode: "real"},
		{name: "real explicit", mode: "real", endpoint: "https://provider.invalid/v1/chat/completions"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			args, env := validTestOptions(t)
			args = append(args, "-mode", testCase.mode)
			if testCase.endpoint != "" {
				args = append(args, "-endpoint", testCase.endpoint)
			}
			if testCase.mode == "real" {
				enableRealTest(t, env)
			}
			opts, err := parseOptions(args, env)
			require.NoError(t, err)
			require.Equal(t, testCase.mode, opts.mode)
			if testCase.mode == "real" && testCase.endpoint == "" {
				require.Equal(t, "https://api.deepseek.com/chat/completions", opts.endpoint)
			}
		})
	}
}

func TestParseOptionsAcceptsReceiptLossWithoutInjectionFlag(t *testing.T) {
	args, env := validTestOptions(t)
	args = append(args, "-fault", "receipt-loss")
	opts, err := parseOptions(args, env)
	require.NoError(t, err)
	require.Equal(t, "receipt-loss", opts.fault)
}

func TestParseOptionsRequiresAllReusableCommands(t *testing.T) {
	args, env := validTestOptions(t)
	require.NoError(t, os.Remove(filepath.Join(env["WORK_E2E_BIN_DIR"], executableName("work-reconcile"))))
	_, err := parseOptions(args, env)
	require.Equal(t, "work_e2e_command_missing", sanitizeError(err))
}

func TestSubprocessEnvironmentAllowlist(t *testing.T) {
	_, env := validTestOptions(t)
	source := make([]string, 0, len(env)+20)
	for name, value := range env {
		source = append(source, name+"="+value)
	}
	for name, value := range map[string]string{
		"H02_ALLOW_PRODUCTION_SECRET": "1", "H02_OTHER": secretMarker,
		"OPENAI_API_KEY": secretMarker, "DEEPSEEK_API_KEY": secretMarker,
		"ALIYUN_API_KEY": secretMarker, "DASHSCOPE_API_KEY": secretMarker,
		"VOLCENGINE_API_KEY": secretMarker, "ARK_API_KEY": secretMarker,
		"AZURE_OPENAI_API_KEY": secretMarker, "WORK_E2E_SECRET_FILE": secretMarker,
		"WORK_E2E_ALLOW_REAL": "1", "UNRELATED_VALUE": secretMarker,
	} {
		source = append(source, name+"="+value)
	}
	child := subprocessEnvironment(source)
	joined := strings.Join(child, "\n")
	for _, name := range []string{
		"WORK_DATABASE_URL", "WORK_CONTENT_MASTER_KEY", "WORK_CONTENT_DIR", "WORK_RUNTIME_VERSION",
		"WORK_TEMPORAL_ADDRESS", "WORK_TEMPORAL_NAMESPACE", "WORK_TEMPORAL_TASK_QUEUE",
		"WORK_TEMPORAL_WORKFLOW_TYPE", "WORK_TEMPORAL_CERT", "WORK_TEMPORAL_KEY",
		"WORK_TEMPORAL_CA", "WORK_TEMPORAL_SERVER_NAME",
	} {
		require.Contains(t, child, name+"="+env[name])
	}
	for _, forbidden := range []string{
		"H02_", "OPENAI_API_KEY", "DEEPSEEK_API_KEY", "ALIYUN_API_KEY", "DASHSCOPE_API_KEY",
		"VOLCENGINE_API_KEY", "ARK_API_KEY", "AZURE_OPENAI_API_KEY", "WORK_E2E_",
		"WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS", "UNRELATED_VALUE", secretMarker,
	} {
		require.NotContains(t, strings.ToUpper(joined), strings.ToUpper(forbidden))
	}
	require.Equal(t, child, subprocessEnvironment(source))
}

func TestFixtureSuccessReturnsOpenAIUsage(t *testing.T) {
	fixture, err := newFixtureProvider("success", "", "fixture-model")
	require.NoError(t, err)
	defer fixture.Close()
	require.True(t, strings.HasPrefix(fixture.Endpoint(), "https://127.0.0.1:"))

	response, err := fixture.server.Client().Post(fixture.Endpoint(), "application/json", strings.NewReader(`{"model":"fixture-model","messages":[]}`))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var body struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens         int `json:"prompt_tokens"`
			CompletionTokens     int `json:"completion_tokens"`
			PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
			PromptTokensDetails  struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	require.Equal(t, "chatcmpl-work-e2e-fixture", body.ID)
	require.Equal(t, "fixture-model", body.Model)
	require.Len(t, body.Choices, 1)
	require.Equal(t, "stop", body.Choices[0].FinishReason)
	require.Equal(t, "assistant", body.Choices[0].Message.Role)
	require.NotEmpty(t, body.Choices[0].Message.Content)
	require.Equal(t, 12, body.Usage.PromptTokens)
	require.Equal(t, 4, body.Usage.CompletionTokens)
	require.Equal(t, 3, body.Usage.PromptCacheHitTokens)
	require.Equal(t, 3, body.Usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, int64(1), fixture.Hits())
}

func TestFixtureStreamingReturnsSSE(t *testing.T) {
	fixture, err := newFixtureProvider("success", "", "fixture-model")
	require.NoError(t, err)
	defer fixture.Close()

	response, err := fixture.server.Client().Post(fixture.Endpoint(), "application/json", strings.NewReader(`{"model":"fixture-model","messages":[],"stream":true,"stream_options":{"include_usage":true}}`))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	text := string(body)
	require.Contains(t, text, `"content":"Fixture provider "`)
	require.Contains(t, text, `"content":"E2E answer."`)
	require.Contains(t, text, `"prompt_cache_hit_tokens":3`)
	require.Contains(t, text, "data: [DONE]")
	require.Equal(t, int64(1), fixture.Hits())
}

func TestFixtureTimeoutCancelsAndRecordsOneHit(t *testing.T) {
	fixture, err := newFixtureProvider("timeout", "", "fixture-model")
	require.NoError(t, err)
	defer fixture.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.Endpoint(), strings.NewReader(`{"model":"fixture-model","messages":[]}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		response, err := fixture.server.Client().Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return fixture.Hits() == 1 }, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("fixture request did not cancel")
	}
	require.Eventually(t, func() bool { return fixture.Canceled() == 1 }, time.Second, time.Millisecond)
	require.Equal(t, int64(1), fixture.Hits())
}

func TestFixtureTimeoutReturnsGatewayTimeoutWithoutClientCancellation(t *testing.T) {
	fixture, err := newFixtureProvider("timeout", "", "fixture-model")
	require.NoError(t, err)
	defer fixture.Close()
	response, err := fixture.server.Client().Post(fixture.Endpoint(), "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusGatewayTimeout, response.StatusCode)
	require.Equal(t, int64(1), fixture.Hits())
	require.Equal(t, int64(1), fixture.Canceled())
}

func TestFixtureReceiptLossUsesSuccessProvider(t *testing.T) {
	fixture, err := newFixtureProvider("receipt-loss", "", "fixture-model")
	require.NoError(t, err)
	defer fixture.Close()
	response, err := fixture.server.Client().Post(fixture.Endpoint(), "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, int64(1), fixture.Hits())
	require.Zero(t, fixture.Canceled())
}

func TestFixtureSecretFilePermissions(t *testing.T) {
	path, err := writeFixtureSecret(t.TempDir())
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.False(t, info.IsDir())
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestParseCredentialOutput(t *testing.T) {
	valid := "credential_id=" + testCredentialID + "\nfingerprint=0123456789abcdef\n"
	credentialID, err := parseCredentialOutput([]byte(valid))
	require.NoError(t, err)
	require.Equal(t, testCredentialID, credentialID)
	for _, invalid := range []string{
		"credential_id=not-a-uuid\nfingerprint=0123456789abcdef\n",
		"credential_id=" + testCredentialID + "\nfingerprint=secret\n",
		"credential_id=" + testCredentialID + "\nfingerprint=0123456789abcdef\napi_key=" + secretMarker + "\n",
		"credential_id=" + testCredentialID + "\ncredential_id=" + testCredentialID + "\nfingerprint=0123456789abcdef\n",
	} {
		_, err := parseCredentialOutput([]byte(invalid))
		require.Equal(t, "provider_setup_output_invalid", sanitizeError(err))
		require.NotContains(t, sanitizeError(err), secretMarker)
	}
}

func TestParseSeedOutput(t *testing.T) {
	valid := "task_id=" + testTaskID + "\nrun_id=" + testRunID + "\nrevision=1\ninput_ref=" + testInputRef + "\nsnapshot_hash=" + testSnapshotHash + "\n"
	seed, err := parseSeedOutput([]byte(valid))
	require.NoError(t, err)
	require.Equal(t, testTaskID, seed.taskID)
	require.Equal(t, testRunID, seed.runID)
	require.Equal(t, testInputRef, seed.inputRef)
	require.Equal(t, testSnapshotHash, seed.snapshotHash)
	for _, invalid := range []string{
		strings.Replace(valid, "revision=1", "revision=2", 1),
		strings.Replace(valid, testRunID, "not-a-uuid", 1),
		strings.Replace(valid, testSnapshotHash, "sha256:bad", 1),
		valid + "prompt=" + secretMarker + "\n",
	} {
		_, err := parseSeedOutput([]byte(invalid))
		require.Equal(t, "seed_output_invalid", sanitizeError(err))
		require.NotContains(t, sanitizeError(err), secretMarker)
	}
}

func TestParseReconcileOutput(t *testing.T) {
	valid := `{"operation_id":"` + testOperationID + `","run_id":"` + testRunID + `","resumed":true,"recovered":"confirmed","receipt_hash":"` + testReceiptHash + `","usage_source":"provider"}`
	require.NoError(t, parseReconcileOutput([]byte(valid), testRunID, testOperationID))
	for _, invalid := range []string{
		strings.Replace(valid, `"resumed":true`, `"resumed":false`, 1),
		strings.Replace(valid, `"confirmed"`, `"unknown"`, 1),
		strings.Replace(valid, testOperationID, testTaskID, 1),
		`{"stderr":"` + secretMarker + `"}`,
	} {
		require.Equal(t, "reconcile_output_invalid", sanitizeError(parseReconcileOutput([]byte(invalid), testRunID, testOperationID)))
	}
}

func TestSanitizeError(t *testing.T) {
	require.Equal(t, "e2e_internal_failure", sanitizeError(errors.New("postgres://user:"+secretMarker+"@db.invalid/work")))
	require.Equal(t, "e2e_timeout", sanitizeError(context.DeadlineExceeded))
	require.Equal(t, "e2e_canceled", sanitizeError(context.Canceled))
	require.Equal(t, "seed_failed", sanitizeError(codeError("seed_failed")))
}

func successfulSnapshot() runSnapshot {
	return runSnapshot{
		runID: testRunID, taskID: testTaskID, runState: "succeeded", workflowID: "run:" + testRunID,
		modelOperationCount: 1, operationID: testOperationID, operationState: "succeeded",
		dispatchGateCount: 1, gateState: "receipt_recorded", receiptCount: 1, receiptResult: "success",
		receiptSlotID: testCredentialID, receiptRef: "content://work/receipt", receiptHash: testReceiptHash,
		receiptReferenceCount: 1, receiptReferenceMatches: true, recoveryCount: 1,
		usageFactCount: 1, usageFactValid: true, usageSource: "provider", usageBindingValid: true, usageCounted: true,
		factInput: pgtype.Int8{Int64: 12, Valid: true}, factOutput: pgtype.Int8{Int64: 4, Valid: true},
		factCached:    pgtype.Int8{Int64: 3, Valid: true},
		usageDaily:    usageAmounts{rows: 1, runs: 1, input: 12, output: 4, cached: 3},
		artifactCount: 1, artifactVersionCount: 1, publishedArtifactCount: 1, publishedArtifactVersionCount: 1,
		providerHits: 1, temporalStatus: "Completed",
	}
}

func timeoutSnapshot() runSnapshot {
	return runSnapshot{
		runID: testRunID, taskID: testTaskID, runState: "waiting", waitReason: "reconcile", workflowID: "run:" + testRunID,
		modelOperationCount: 1, operationID: testOperationID, operationState: "dispatching",
		dispatchGateCount: 1, gateState: "consumed", providerHits: 1, providerCanceled: 1, temporalStatus: "Running",
	}
}

func TestEvidencePredicate(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		require.Empty(t, evidenceViolation("fixture", "success", successfulSnapshot()))
	})
	t.Run("success requires one fixture hit", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.providerHits = 2
		require.Equal(t, "provider_hit_count_invalid", evidenceViolation("fixture", "success", snapshot))
	})
	t.Run("real does not fabricate hit count", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.providerHits = 0
		require.Empty(t, evidenceViolation("real", "success", snapshot))
	})
	t.Run("success requires usage and publication", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.usageFactCount = 0
		require.Equal(t, "success_evidence_invalid", evidenceViolation("fixture", "success", snapshot))
		snapshot = successfulSnapshot()
		snapshot.publishedArtifactVersionCount = 0
		require.Equal(t, "success_evidence_invalid", evidenceViolation("fixture", "success", snapshot))
	})
	t.Run("success requires registered receipt", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.receiptReferenceMatches = false
		require.Equal(t, "success_evidence_invalid", evidenceViolation("fixture", "success", snapshot))
	})
	t.Run("timeout fail closed", func(t *testing.T) {
		require.Empty(t, evidenceViolation("fixture", "timeout", timeoutSnapshot()))
	})
	t.Run("timeout requires observed fixture cancellation", func(t *testing.T) {
		snapshot := timeoutSnapshot()
		snapshot.providerCanceled = 0
		require.Equal(t, "timeout_evidence_invalid", evidenceViolation("fixture", "timeout", snapshot))
		require.Empty(t, evidenceViolation("real", "timeout", snapshot))
	})
	t.Run("timeout rejects receipt", func(t *testing.T) {
		snapshot := timeoutSnapshot()
		snapshot.receiptCount = 1
		require.Equal(t, "timeout_evidence_invalid", evidenceViolation("fixture", "timeout", snapshot))
	})
	t.Run("timeout rejects new usage", func(t *testing.T) {
		snapshot := timeoutSnapshot()
		snapshot.usageDaily.input = 1
		require.Equal(t, "timeout_evidence_invalid", evidenceViolation("fixture", "timeout", snapshot))
	})
	t.Run("timeout failed workflow", func(t *testing.T) {
		snapshot := timeoutSnapshot()
		snapshot.runState = "failed"
		snapshot.operationState = "unknown"
		snapshot.temporalStatus = "Failed"
		require.Empty(t, evidenceViolation("fixture", "timeout", snapshot))
	})
	t.Run("receipt loss reconciled", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.operationState = "reconciled"
		snapshot.reconciled = true
		require.Empty(t, evidenceViolation("fixture", "receipt-loss", snapshot))
	})
	t.Run("receipt loss requires reconciliation", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.operationState = "reconciled"
		require.Equal(t, "receipt_loss_evidence_invalid", evidenceViolation("fixture", "receipt-loss", snapshot))
	})
	t.Run("cardinality", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.modelOperationCount = 2
		require.Equal(t, "evidence_cardinality_invalid", evidenceViolation("fixture", "success", snapshot))
		snapshot = successfulSnapshot()
		snapshot.dispatchGateCount = 0
		require.Equal(t, "evidence_cardinality_invalid", evidenceViolation("fixture", "success", snapshot))
	})
}

func TestVerifyReceiptReferenceUsesBodyHashAndTrustedDocumentHash(t *testing.T) {
	input, output, cached := int64(12), int64(4), int64(3)
	document := canonical.ModelReceipt{
		ReceiptID: testCredentialID,
		Binding: canonical.Binding{
			OrgID: "org_staging", TaskID: testTaskID, RunID: testRunID,
			SnapshotID: testInputRef, RuntimeVersion: "runtime-e2e",
		},
		LogicalKey: canonical.LogicalKey1, OperationID: testOperationID,
		DispatchAttemptID: testConfigID, ExecutionID: testInputRef,
		RequestHash: testSnapshotHash, WriterGatewayID: testCredentialID,
		RecordedAtUnixMs: 1_700_000_000_000, Outcome: canonical.OutcomeSucceeded,
		Content:      &canonical.Reference{RefID: testInputRef, Hash: testReceiptHash},
		ContentBytes: 12,
		Usage: canonical.Usage{
			Source: canonical.UsageProvider, InputTokens: &input, OutputTokens: &output, CachedInputTokens: &cached,
		},
	}
	body, err := document.Canonical()
	require.NoError(t, err)
	documentHash, err := document.Hash()
	require.NoError(t, err)
	bodyHash, err := canonical.BodyHash(body)
	require.NoError(t, err)
	require.NotEqual(t, documentHash, bodyHash)
	snapshot := successfulSnapshot()
	snapshot.receiptHash = documentHash
	snapshot.receiptRef = "content://work/receipt"
	opts := options{org: "org_staging"}
	seed := seedResult{taskID: testTaskID, runID: testRunID}
	reference := contentref.Reference{
		RefID: testCredentialID, OrgID: opts.org, TaskID: seed.taskID, RunID: seed.runID,
		ExecutionID: testInputRef, Kind: contentref.KindReceipt, ContentRef: snapshot.receiptRef,
		ContentHash: bodyHash, Bytes: int64(len(body)), WriterKind: contentref.WriterEgress,
		SlotState: contentref.SlotCommitted,
	}
	require.True(t, verifyReceiptReference(reference, body, snapshot, opts, seed))
	reference.ContentHash = documentHash
	require.False(t, verifyReceiptReference(reference, body, snapshot, opts, seed))
}

func TestUsageFactMatchesDaily(t *testing.T) {
	t.Run("provider delta matches exactly once", func(t *testing.T) {
		require.True(t, usageFactMatchesDaily(successfulSnapshot()))
	})
	t.Run("double counted daily delta is rejected", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.usageDaily.input = 24
		require.False(t, usageFactMatchesDaily(snapshot))
	})
	t.Run("duplicate zero-token run count is rejected", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.factInput = pgtype.Int8{Int64: 0, Valid: true}
		snapshot.factOutput = pgtype.Int8{Int64: 0, Valid: true}
		snapshot.factCached = pgtype.Int8{Int64: 0, Valid: true}
		snapshot.usageDaily = usageAmounts{rows: 1, runs: 2}
		require.False(t, usageFactMatchesDaily(snapshot))
	})
	t.Run("missing cache count is not guessed", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.usageSource = "unavailable"
		snapshot.usageCounted = false
		snapshot.factInput = pgtype.Int8{}
		snapshot.factOutput = pgtype.Int8{}
		snapshot.factCached = pgtype.Int8{}
		snapshot.usageDaily = usageAmounts{}
		require.True(t, usageFactMatchesDaily(snapshot))
	})
	t.Run("unavailable usage cannot mutate daily totals", func(t *testing.T) {
		snapshot := successfulSnapshot()
		snapshot.usageSource = "unavailable"
		snapshot.usageCounted = false
		snapshot.factInput = pgtype.Int8{}
		snapshot.factOutput = pgtype.Int8{}
		snapshot.factCached = pgtype.Int8{}
		require.False(t, usageFactMatchesDaily(snapshot))
	})
}

func TestReceiptLossReadyRequiresDurableFault(t *testing.T) {
	snapshot := timeoutSnapshot()
	snapshot.recoveryCount = 1
	snapshot.runState = "active"
	snapshot.waitReason = ""
	require.False(t, receiptLossReady(snapshot))
	snapshot.runState = "waiting"
	snapshot.waitReason = "reconcile"
	require.True(t, receiptLossReady(snapshot))
	snapshot.gateState = "receipt_recorded"
	snapshot.receiptCount = 1
	require.True(t, receiptLossReady(snapshot))
	snapshot.recoveryCount = 0
	require.False(t, receiptLossReady(snapshot))
}
