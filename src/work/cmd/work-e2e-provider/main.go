package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/we-meet/work/internal/canonical"
	"github.com/we-meet/work/internal/content"
	"github.com/we-meet/work/internal/contentref"
	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/dispatch"
	"github.com/we-meet/work/internal/receipt"
	"github.com/we-meet/work/internal/runflow"
)

const usageText = `usage:
  work-e2e-provider -mode fixture|real -provider aliyun|volcengine|deepseek \
      -fault success|timeout|receipt-loss -org ORG -actor SUBJECT \
      -model MODEL -region REGION [-endpoint URL] [-timeout 10m]

Staging only. Fixture mode uses a loopback HTTPS fake provider and fake secret.
It requires WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS=1 on both runner and egress.
Real mode requires WORK_E2E_ALLOW_REAL=1 and WORK_E2E_SECRET_FILE.
Receipt loss requires an external staging harness that crashes egress after output
staging and before receipt attach.
`

var (
	errHelp       = errors.New("help requested")
	uuidPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hashPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	fingerprintRE = regexp.MustCompile(`^[0-9a-f]{16}$`)
	regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

type runnerError struct{ code string }

func (e *runnerError) Error() string { return e.code }

func codeError(code string) error { return &runnerError{code: code} }

type commandPaths struct {
	seed      string
	setup     string
	reconcile string
}

type options struct {
	mode       string
	provider   string
	fault      string
	org        string
	actor      string
	model      string
	region     string
	endpoint   string
	timeout    time.Duration
	secretFile string
	commands   commandPaths
}

type seedResult struct {
	taskID       string
	runID        string
	inputRef     string
	snapshotHash string
}

type evidence struct {
	Mode                 string `json:"mode"`
	Provider             string `json:"provider"`
	Fault                string `json:"fault"`
	Org                  string `json:"org"`
	Actor                string `json:"actor"`
	Model                string `json:"model"`
	Region               string `json:"region"`
	RunID                string `json:"run_id"`
	TaskID               string `json:"task_id"`
	OperationID          string `json:"operation_id"`
	ProviderHits         int64  `json:"provider_hits"`
	RunState             string `json:"run_state"`
	OperationState       string `json:"operation_state"`
	ReceiptCount         int    `json:"receipt_count"`
	UsageFactCount       int    `json:"usage_fact_count"`
	ArtifactCount        int    `json:"artifact_count"`
	ArtifactVersionCount int    `json:"artifact_version_count"`
	Reconciled           bool   `json:"reconciled"`
}

type usageAmounts struct {
	rows   int
	runs   int64
	input  int64
	output int64
	cached int64
}

type runSnapshot struct {
	runID                         string
	taskID                        string
	runState                      string
	waitReason                    string
	workflowID                    string
	modelOperationCount           int
	operationID                   string
	operationState                string
	dispatchGateCount             int
	gateState                     string
	receiptCount                  int
	receiptResult                 string
	receiptSlotID                 string
	receiptRef                    string
	receiptHash                   string
	receiptReferenceCount         int
	receiptReferenceMatches       bool
	recoveryCount                 int
	usageFactCount                int
	usageFactValid                bool
	usageSource                   string
	usageBindingValid             bool
	usageCounted                  bool
	factInput                     pgtype.Int8
	factOutput                    pgtype.Int8
	factCached                    pgtype.Int8
	usageDaily                    usageAmounts
	baselineUsageDaily            usageAmounts
	artifactCount                 int
	artifactVersionCount          int
	publishedArtifactCount        int
	publishedArtifactVersionCount int
	providerHits                  int64
	providerCanceled              int64
	temporalStatus                string
	reconciled                    bool
}

func main() {
	env := environmentMap(os.Environ())
	opts, err := parseOptions(os.Args[1:], env)
	if errors.Is(err, errHelp) {
		fmt.Fprint(os.Stdout, usageText)
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "work-e2e-provider: %s\n", sanitizeError(err))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	result, err := execute(ctx, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "work-e2e-provider: %s\n", sanitizeError(err))
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fmt.Fprintln(os.Stderr, "work-e2e-provider: evidence_output_failed")
		os.Exit(1)
	}
}

func parseOptions(args []string, env map[string]string) (options, error) {
	normalized := make(map[string]string, len(env))
	for name, value := range env {
		normalized[strings.ToUpper(name)] = value
	}
	env = normalized
	var opts options
	fs := flag.NewFlagSet("work-e2e-provider", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.mode, "mode", "", "fixture or real")
	fs.StringVar(&opts.provider, "provider", "", "aliyun, volcengine, or deepseek")
	fs.StringVar(&opts.fault, "fault", "", "success, timeout, or receipt-loss")
	fs.StringVar(&opts.org, "org", "", "staging organization id")
	fs.StringVar(&opts.actor, "actor", "", "active organization owner subject")
	fs.StringVar(&opts.model, "model", "", "provider model id")
	fs.StringVar(&opts.region, "region", "", "provider region")
	fs.StringVar(&opts.endpoint, "endpoint", "", "full OpenAI-compatible chat completions URL")
	fs.DurationVar(&opts.timeout, "timeout", 10*time.Minute, "overall evidence deadline")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options{}, errHelp
		}
		return options{}, codeError("invalid_flags")
	}
	if fs.NArg() != 0 {
		return options{}, codeError("invalid_flags")
	}
	if opts.mode != "fixture" && opts.mode != "real" {
		return options{}, codeError("invalid_mode")
	}
	switch opts.provider {
	case "aliyun", "volcengine", "deepseek":
	default:
		return options{}, codeError("invalid_provider")
	}
	switch opts.fault {
	case "success", "timeout", "receipt-loss":
	default:
		return options{}, codeError("invalid_fault")
	}
	if !validText(opts.org, 128) || !validText(opts.actor, 128) {
		return options{}, codeError("invalid_identity")
	}
	if !validText(opts.model, 120) {
		return options{}, codeError("invalid_model")
	}
	if !validText(opts.region, 128) || !regionPattern.MatchString(opts.region) {
		return options{}, codeError("invalid_region")
	}
	if opts.timeout <= 0 || opts.timeout > 24*time.Hour {
		return options{}, codeError("invalid_timeout")
	}
	if _, present := env["H02_ALLOW_PRODUCTION_SECRET"]; present {
		return options{}, codeError("production_secret_flag_forbidden")
	}
	if err := validateEnvironment(env); err != nil {
		return options{}, err
	}
	if opts.mode == "fixture" && env["WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS"] != "1" {
		return options{}, codeError("fixture_tls_opt_in_required")
	}
	if opts.mode == "real" {
		if env["WORK_E2E_ALLOW_REAL"] != "1" {
			return options{}, codeError("real_mode_not_allowed")
		}
		opts.secretFile = env["WORK_E2E_SECRET_FILE"]
		if !validPath(opts.secretFile) {
			return options{}, codeError("real_secret_file_required")
		}
		info, err := os.Stat(opts.secretFile)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 ||
			(runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
			return options{}, codeError("real_secret_file_invalid")
		}
	}
	if opts.endpoint == "" && opts.mode == "real" {
		opts.endpoint = defaultEndpoint(opts.provider, opts.region)
	}
	if !validEndpoint(opts.endpoint, opts.mode) {
		return options{}, codeError("invalid_endpoint")
	}
	binDir := env["WORK_E2E_BIN_DIR"]
	if !validPath(binDir) {
		return options{}, codeError("work_e2e_bin_dir_required")
	}
	commands, err := locateCommands(binDir)
	if err != nil {
		return options{}, err
	}
	opts.commands = commands
	return opts, nil
}

func validateEnvironment(env map[string]string) error {
	for _, name := range []string{
		"WORK_DATABASE_URL", "WORK_CONTENT_MASTER_KEY", "WORK_CONTENT_DIR", "WORK_RUNTIME_VERSION",
		"WORK_TEMPORAL_ADDRESS", "WORK_TEMPORAL_NAMESPACE", "WORK_TEMPORAL_TASK_QUEUE",
		"WORK_TEMPORAL_WORKFLOW_TYPE", "WORK_TEMPORAL_CERT", "WORK_TEMPORAL_KEY",
		"WORK_TEMPORAL_CA", "WORK_TEMPORAL_SERVER_NAME",
	} {
		if !validPath(env[name]) {
			return codeError("required_environment_missing")
		}
	}
	if env["WORK_TEMPORAL_WORKFLOW_TYPE"] != runflow.WorkflowAdvanceName {
		return codeError("temporal_workflow_type_invalid")
	}
	if !validText(env["WORK_RUNTIME_VERSION"], 128) {
		return codeError("runtime_version_invalid")
	}
	if _, err := content.EncodeMasterKey(env["WORK_CONTENT_MASTER_KEY"]); err != nil {
		return codeError("content_master_key_invalid")
	}
	return nil
}

func validText(value string, limit int) bool {
	return value != "" && len(value) <= limit && strings.TrimSpace(value) == value &&
		strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

func validPath(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsRune(value, '\x00')
}

func validEndpoint(value string, mode string) bool {
	if mode == "fixture" && value == "" {
		return true
	}
	if value == "" || strings.TrimSpace(value) != value {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" {
		return false
	}
	if mode == "real" {
		return parsed.Scheme == "https"
	}
	if parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(parsed.Hostname())
	return ip != nil && ip.IsLoopback()
}

func defaultEndpoint(provider, region string) string {
	switch provider {
	case "aliyun":
		return "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions"
	case "volcengine":
		return "https://ark." + region + ".volces.com/api/v3/chat/completions"
	default:
		return "https://api.deepseek.com/chat/completions"
	}
}

func locateCommands(binDir string) (commandPaths, error) {
	info, err := os.Stat(binDir)
	if err != nil || !info.IsDir() {
		return commandPaths{}, codeError("work_e2e_bin_dir_invalid")
	}
	paths := commandPaths{}
	for _, item := range []struct {
		name string
		dest *string
	}{
		{name: "work-e2e-seed", dest: &paths.seed},
		{name: "work-provider-setup", dest: &paths.setup},
		{name: "work-reconcile", dest: &paths.reconcile},
	} {
		path := filepath.Join(binDir, executableName(item.name))
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return commandPaths{}, codeError("work_e2e_command_missing")
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			return commandPaths{}, codeError("work_e2e_command_not_executable")
		}
		*item.dest = path
	}
	return paths, nil
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func execute(ctx context.Context, opts options) (evidence, error) {
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	endpoint := opts.endpoint
	secretFile := opts.secretFile
	var fixture *fixtureProvider
	if opts.mode == "fixture" {
		var err error
		fixture, err = newFixtureProvider(opts.fault, endpoint, opts.model)
		if err != nil {
			return evidence{}, codeError("fixture_server_failed")
		}
		defer fixture.Close()
		endpoint = fixture.Endpoint()
		dir, err := os.MkdirTemp("", "work-e2e-provider-")
		if err != nil {
			return evidence{}, codeError("fixture_secret_failed")
		}
		defer os.RemoveAll(dir)
		secretFile, err = writeFixtureSecret(dir)
		if err != nil {
			return evidence{}, codeError("fixture_secret_failed")
		}
	}

	pool, err := workdb.OpenPool(ctx, os.Getenv("WORK_DATABASE_URL"), "work-e2e-provider")
	if err != nil {
		return evidence{}, codeError("database_unavailable")
	}
	defer pool.Close()
	masterKey, err := content.EncodeMasterKey(os.Getenv("WORK_CONTENT_MASTER_KEY"))
	if err != nil {
		return evidence{}, codeError("content_master_key_invalid")
	}
	store, err := content.NewLocal(masterKey, os.Getenv("WORK_CONTENT_DIR"), 1)
	if err != nil {
		return evidence{}, codeError("content_store_unavailable")
	}
	temporal, err := dispatch.NewTemporal(dispatch.TemporalConfig{
		Address: os.Getenv("WORK_TEMPORAL_ADDRESS"), Namespace: os.Getenv("WORK_TEMPORAL_NAMESPACE"),
		TaskQueue: os.Getenv("WORK_TEMPORAL_TASK_QUEUE"), WorkflowType: os.Getenv("WORK_TEMPORAL_WORKFLOW_TYPE"),
		CertFile: os.Getenv("WORK_TEMPORAL_CERT"), KeyFile: os.Getenv("WORK_TEMPORAL_KEY"),
		CAFile: os.Getenv("WORK_TEMPORAL_CA"), ServerName: os.Getenv("WORK_TEMPORAL_SERVER_NAME"),
	})
	if err != nil {
		return evidence{}, codeError("temporal_unavailable")
	}
	defer temporal.Close()

	if err := checkEvidenceReadAccess(ctx, pool, opts.org); err != nil {
		return evidence{}, err
	}
	childEnv := subprocessEnvironment(os.Environ())
	if err := configureProvider(ctx, opts, childEnv, secretFile, endpoint); err != nil {
		return evidence{}, err
	}
	baseline, err := readUsageBaseline(ctx, pool, opts)
	if err != nil {
		return evidence{}, err
	}
	seed, err := seedRun(ctx, opts, childEnv)
	if err != nil {
		return evidence{}, err
	}
	snapshot, err := waitForEvidence(ctx, pool, store, temporal, opts, seed, baseline, fixture, false)
	if err != nil {
		return evidence{}, err
	}
	reconciled := false
	if opts.fault == "receipt-loss" {
		if err := reconcileFromReceipt(ctx, opts, childEnv, seed, snapshot.operationID); err != nil {
			return evidence{}, err
		}
		reconciled = true
		snapshot, err = waitForEvidence(ctx, pool, store, temporal, opts, seed, baseline, fixture, true)
		if err != nil {
			return evidence{}, err
		}
	}
	if violation := evidenceViolation(opts.mode, opts.fault, snapshot); violation != "" {
		return evidence{}, codeError(violation)
	}
	return evidence{
		Mode: opts.mode, Provider: opts.provider, Fault: opts.fault, Org: opts.org, Actor: opts.actor,
		Model: opts.model, Region: opts.region, RunID: seed.runID, TaskID: seed.taskID,
		OperationID: snapshot.operationID, ProviderHits: snapshot.providerHits,
		RunState: snapshot.runState, OperationState: snapshot.operationState,
		ReceiptCount: snapshot.receiptCount, UsageFactCount: snapshot.usageFactCount,
		ArtifactCount: snapshot.artifactCount, ArtifactVersionCount: snapshot.artifactVersionCount,
		Reconciled: reconciled,
	}, nil
}

func configureProvider(ctx context.Context, opts options, env []string, secretFile, endpoint string) error {
	output, err := runChild(ctx, opts.commands.setup, env, []string{
		"credential", "-org", opts.org, "-provider", opts.provider, "-actor", opts.actor,
		"-secret-file", secretFile,
	})
	if err != nil {
		return codeError("provider_credential_failed")
	}
	credentialID, err := parseCredentialOutput(output)
	if err != nil {
		return err
	}
	output, err = runChild(ctx, opts.commands.setup, env, []string{
		"config", "-org", opts.org, "-provider", opts.provider, "-credential-id", credentialID,
		"-model", opts.model, "-region", opts.region, "-endpoint", endpoint, "-actor", opts.actor,
	})
	if err != nil {
		return codeError("provider_config_failed")
	}
	if _, err := parseConfigOutput(output); err != nil {
		return err
	}
	return nil
}

func seedRun(ctx context.Context, opts options, env []string) (seedResult, error) {
	requestID := "provider-e2e-" + uuid.NewString()
	output, err := runChild(ctx, opts.commands.seed, env, []string{
		"-org", opts.org, "-actor", opts.actor, "-goal", "整理一段试点验收说明",
		"-template", "summary", "-permission-mode", "auto_readonly",
		"-client-request-id", requestID, "-content-dir", os.Getenv("WORK_CONTENT_DIR"),
	})
	if err != nil {
		return seedResult{}, codeError("seed_failed")
	}
	return parseSeedOutput(output)
}

func reconcileFromReceipt(ctx context.Context, opts options, env []string, seed seedResult, operationID string) error {
	if !validUUID(operationID) {
		return codeError("operation_id_invalid")
	}
	output, err := runChild(ctx, opts.commands.reconcile, env, []string{
		"-org", opts.org, "-operation", operationID, "-run", seed.runID,
		"-finish-from-receipt", "-resume",
	})
	if err != nil {
		return codeError("receipt_loss_reconcile_failed")
	}
	return parseReconcileOutput(output, seed.runID, operationID)
}

func runChild(ctx context.Context, path string, env []string, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Stderr = io.Discard
	stdout := &boundedOutput{limit: 1 << 20}
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

type boundedOutput struct {
	data  []byte
	limit int
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	written := len(p)
	remaining := b.limit - len(b.data)
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.data = append(b.data, p...)
	}
	return written, nil
}

func (b *boundedOutput) Bytes() []byte { return b.data }

func subprocessEnvironment(source []string) []string {
	allowed := []string{
		"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "SYSTEMDRIVE", "TEMP", "TMP", "HOME",
		"WORK_DATABASE_URL", "WORK_CONTENT_MASTER_KEY", "WORK_CONTENT_DIR", "WORK_RUNTIME_VERSION",
		"WORK_TEMPORAL_ADDRESS", "WORK_TEMPORAL_NAMESPACE", "WORK_TEMPORAL_TASK_QUEUE",
		"WORK_TEMPORAL_WORKFLOW_TYPE", "WORK_TEMPORAL_CERT", "WORK_TEMPORAL_KEY",
		"WORK_TEMPORAL_CA", "WORK_TEMPORAL_SERVER_NAME",
	}
	values := environmentMap(source)
	result := make([]string, 0, len(allowed))
	for _, name := range allowed {
		if value, ok := values[name]; ok {
			result = append(result, name+"="+value)
		}
	}
	sort.Strings(result)
	return result
}

func environmentMap(source []string) map[string]string {
	result := make(map[string]string, len(source))
	for _, item := range source {
		name, value, ok := strings.Cut(item, "=")
		if ok && name != "" {
			result[strings.ToUpper(name)] = value
		}
	}
	return result
}

func parseCredentialOutput(output []byte) (string, error) {
	values, err := parseKeyValueOutput(output, "credential_id", "fingerprint")
	if err != nil {
		return "", codeError("provider_setup_output_invalid")
	}
	if !validUUID(values["credential_id"]) || !fingerprintRE.MatchString(values["fingerprint"]) {
		return "", codeError("provider_setup_output_invalid")
	}
	return values["credential_id"], nil
}

func parseConfigOutput(output []byte) (string, error) {
	values, err := parseKeyValueOutput(output, "config_id")
	if err != nil || !validUUID(values["config_id"]) {
		return "", codeError("provider_setup_output_invalid")
	}
	return values["config_id"], nil
}

func parseSeedOutput(output []byte) (seedResult, error) {
	values, err := parseKeyValueOutput(output, "task_id", "run_id", "revision", "input_ref", "snapshot_hash")
	if err != nil {
		return seedResult{}, codeError("seed_output_invalid")
	}
	if !validUUID(values["task_id"]) || !validUUID(values["run_id"]) || !validUUID(values["input_ref"]) ||
		!hashPattern.MatchString(values["snapshot_hash"]) || values["revision"] != "1" {
		return seedResult{}, codeError("seed_output_invalid")
	}
	return seedResult{taskID: values["task_id"], runID: values["run_id"], inputRef: values["input_ref"], snapshotHash: values["snapshot_hash"]}, nil
}

func parseReconcileOutput(output []byte, runID, operationID string) error {
	var parsed struct {
		OperationID string `json:"operation_id"`
		RunID       string `json:"run_id"`
		Resumed     bool   `json:"resumed"`
		Recovered   string `json:"recovered"`
		ReceiptHash string `json:"receipt_hash"`
		UsageSource string `json:"usage_source"`
	}
	if len(output) == 0 || json.Unmarshal(output, &parsed) != nil || parsed.OperationID != operationID ||
		parsed.RunID != runID || !parsed.Resumed || !validUUID(parsed.OperationID) || !validUUID(parsed.RunID) {
		return codeError("reconcile_output_invalid")
	}
	switch parsed.Recovered {
	case "confirmed", "already_confirmed":
	default:
		return codeError("reconcile_output_invalid")
	}
	if parsed.ReceiptHash != "" && !hashPattern.MatchString(parsed.ReceiptHash) {
		return codeError("reconcile_output_invalid")
	}
	switch parsed.UsageSource {
	case "provider", "gateway_estimate", "unavailable":
	default:
		return codeError("reconcile_output_invalid")
	}
	return nil
}

func parseKeyValueOutput(output []byte, allowed ...string) (map[string]string, error) {
	if len(output) == 0 || len(output) > 1<<20 || bytesContains(output, 0) {
		return nil, errors.New("invalid output")
	}
	keys := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		keys[key] = true
	}
	values := make(map[string]string, len(allowed))
	lines := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	if len(lines) > len(allowed) {
		return nil, errors.New("invalid output")
	}
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		name, value, ok := strings.Cut(line, "=")
		if !ok || !keys[name] || value == "" || strings.TrimSpace(value) != value || values[name] != "" {
			return nil, errors.New("invalid output")
		}
		values[name] = value
	}
	for _, name := range allowed {
		if values[name] == "" {
			return nil, errors.New("invalid output")
		}
	}
	return values, nil
}

func bytesContains(value []byte, target byte) bool {
	for _, item := range value {
		if item == target {
			return true
		}
	}
	return false
}

func validUUID(value string) bool { return uuidPattern.MatchString(value) }

func checkEvidenceReadAccess(ctx context.Context, pool *pgxpool.Pool, orgID string) error {
	var autoReadonly bool
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT allow_auto_readonly FROM work.org_policy WHERE org_id=$1`, orgID).Scan(&autoReadonly)
	})
	if err != nil || !autoReadonly {
		return codeError("staging_policy_not_ready")
	}
	var accessible int
	err = workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM work.run WHERE false)+
			(SELECT count(*) FROM work.operation WHERE false)+
			(SELECT count(*) FROM work.dispatch_delivery WHERE false)+
			(SELECT count(*) FROM work.egress_output_recovery WHERE false)+
			(SELECT count(*) FROM work.operation_usage_fact WHERE false)+
			(SELECT count(*) FROM work.usage_daily WHERE false)+
			(SELECT count(*) FROM work.artifact WHERE false)+
			(SELECT count(*) FROM work.artifact_version WHERE false)+
			CASE WHEN has_function_privilege('work.resolve_content_reference(text,uuid)','EXECUTE')
				THEN 0 ELSE 1 END`).Scan(&accessible)
	})
	if err != nil {
		if ctx.Err() != nil {
			return codeError(sanitizeError(ctx.Err()))
		}
		return codeError("evidence_read_privilege_missing")
	}
	if accessible != 0 {
		return codeError("evidence_read_privilege_missing")
	}
	return nil
}

func readUsageBaseline(ctx context.Context, pool *pgxpool.Pool, opts options) (usageAmounts, error) {
	var totals usageAmounts
	err := workdb.WithWorkerOrgContext(ctx, pool, opts.org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*), COALESCE(sum(run_count),0),
			COALESCE(sum(input_tokens),0), COALESCE(sum(output_tokens),0), COALESCE(sum(cached_input_tokens),0)
			FROM work.usage_daily WHERE org_id=$1 AND subject_id=$2 AND provider=$3 AND model=$4`,
			opts.org, opts.actor, opts.provider, opts.model).Scan(
			&totals.rows, &totals.runs, &totals.input, &totals.output, &totals.cached)
	})
	if err != nil {
		return usageAmounts{}, codeError("evidence_query_failed")
	}
	return totals, nil
}

func readSnapshot(ctx context.Context, pool *pgxpool.Pool, store content.Store, opts options, seed seedResult, baseline usageAmounts) (runSnapshot, error) {
	var snapshot runSnapshot
	err := workdb.WithWorkerOrgContext(ctx, pool, opts.org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			WITH model_ops AS (
				SELECT id, state FROM work.operation
				WHERE org_id=$1 AND run_id=$2 AND kind='model'
			), gates AS (
				SELECT d.* FROM work.dispatch_delivery d
				JOIN model_ops o ON o.id=d.operation_id
				WHERE d.org_id=$1
			)
			SELECT r.id::text, r.task_id::text, r.state, COALESCE(r.wait_reason,''), r.workflow_id,
			       (SELECT count(*) FROM model_ops),
			       COALESCE((SELECT id::text FROM model_ops ORDER BY id LIMIT 1),''),
			       COALESCE((SELECT state FROM model_ops ORDER BY id LIMIT 1),''),
			       (SELECT count(*) FROM gates),
			       COALESCE((SELECT gate_state FROM gates LIMIT 1),''),
			       COALESCE((SELECT CASE WHEN gate_state='receipt_recorded'
			            AND receipt_ref IS NOT NULL AND receipt_hash IS NOT NULL AND receipt_result IS NOT NULL
			            THEN 1 ELSE 0 END FROM gates),0),
			       COALESCE((SELECT receipt_result FROM gates LIMIT 1),''),
			       COALESCE((SELECT receipt_slot_id::text FROM gates LIMIT 1),''),
			       COALESCE((SELECT receipt_ref FROM gates LIMIT 1),''),
			       COALESCE((SELECT receipt_hash FROM gates LIMIT 1),''),
			       (SELECT count(*) FROM work.egress_output_recovery e JOIN model_ops o ON o.id=e.operation_id
			        WHERE e.org_id=$1 AND e.run_id=$2),
			       (SELECT count(*) FROM work.operation_usage_fact f JOIN model_ops o ON o.id=f.operation_id
			        WHERE f.org_id=$1),
			       COALESCE((SELECT f.usage_source FROM work.operation_usage_fact f JOIN model_ops o ON o.id=f.operation_id
			        WHERE f.org_id=$1 LIMIT 1),''),
			       COALESCE((SELECT bool_and(f.subject_id=$5 AND f.provider=$3 AND f.model=$4
			            AND f.usage_date IS NOT NULL) FROM work.operation_usage_fact f
			        JOIN model_ops o ON o.id=f.operation_id WHERE f.org_id=$1),false),
			       COALESCE((SELECT f.counted_in_usage_daily FROM work.operation_usage_fact f JOIN model_ops o ON o.id=f.operation_id
			        WHERE f.org_id=$1 LIMIT 1),false),
			       (SELECT sum(f.input_tokens) FROM work.operation_usage_fact f JOIN model_ops o ON o.id=f.operation_id
			        WHERE f.org_id=$1),
			       (SELECT sum(f.output_tokens) FROM work.operation_usage_fact f JOIN model_ops o ON o.id=f.operation_id
			        WHERE f.org_id=$1),
			       (SELECT sum(f.cached_input_tokens) FROM work.operation_usage_fact f JOIN model_ops o ON o.id=f.operation_id
			        WHERE f.org_id=$1),
			       (SELECT count(*) FROM work.usage_daily
			        WHERE org_id=$1 AND subject_id=$5 AND provider=$3 AND model=$4),
			       (SELECT COALESCE(sum(run_count),0) FROM work.usage_daily
			        WHERE org_id=$1 AND subject_id=$5 AND provider=$3 AND model=$4),
			       (SELECT COALESCE(sum(input_tokens),0) FROM work.usage_daily
			        WHERE org_id=$1 AND subject_id=$5 AND provider=$3 AND model=$4),
			       (SELECT COALESCE(sum(output_tokens),0) FROM work.usage_daily
			        WHERE org_id=$1 AND subject_id=$5 AND provider=$3 AND model=$4),
			       (SELECT COALESCE(sum(cached_input_tokens),0) FROM work.usage_daily
			        WHERE org_id=$1 AND subject_id=$5 AND provider=$3 AND model=$4),
			       (SELECT count(*) FROM work.artifact WHERE org_id=$1 AND task_id=$6::uuid),
			       (SELECT count(*) FROM work.artifact_version v JOIN work.artifact a
			          ON a.id=v.artifact_id AND a.org_id=v.org_id
			        WHERE a.org_id=$1 AND a.task_id=$6::uuid),
			       (SELECT count(*) FROM work.artifact a WHERE a.org_id=$1 AND a.task_id=$6::uuid
			          AND a.state='published' AND EXISTS (SELECT 1 FROM work.artifact_version v
			            WHERE v.artifact_id=a.id AND v.org_id=a.org_id AND v.state='published'
			              AND v.provenance->>'run_id'=$2::text)),
			       (SELECT count(*) FROM work.artifact_version v JOIN work.artifact a
			          ON a.id=v.artifact_id AND a.org_id=v.org_id
			        WHERE a.org_id=$1 AND a.task_id=$6::uuid AND v.state='published'
			          AND v.provenance->>'run_id'=$2::text)
			FROM work.run r WHERE r.id=$2 AND r.org_id=$1`,
			opts.org, seed.runID, opts.provider, opts.model, opts.actor, seed.taskID,
		).Scan(
			&snapshot.runID, &snapshot.taskID, &snapshot.runState, &snapshot.waitReason, &snapshot.workflowID,
			&snapshot.modelOperationCount, &snapshot.operationID, &snapshot.operationState,
			&snapshot.dispatchGateCount, &snapshot.gateState, &snapshot.receiptCount, &snapshot.receiptResult,
			&snapshot.receiptSlotID, &snapshot.receiptRef, &snapshot.receiptHash, &snapshot.recoveryCount,
			&snapshot.usageFactCount, &snapshot.usageSource, &snapshot.usageBindingValid, &snapshot.usageCounted,
			&snapshot.factInput, &snapshot.factOutput, &snapshot.factCached,
			&snapshot.usageDaily.rows, &snapshot.usageDaily.runs,
			&snapshot.usageDaily.input, &snapshot.usageDaily.output, &snapshot.usageDaily.cached,
			&snapshot.artifactCount, &snapshot.artifactVersionCount,
			&snapshot.publishedArtifactCount, &snapshot.publishedArtifactVersionCount,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return runSnapshot{}, codeError("seeded_run_not_found")
	}
	if err != nil {
		return runSnapshot{}, codeError("evidence_query_failed")
	}
	if snapshot.runID != seed.runID || snapshot.taskID != seed.taskID || snapshot.workflowID != "run:"+seed.runID {
		return runSnapshot{}, codeError("seed_binding_mismatch")
	}
	snapshot.baselineUsageDaily = baseline
	snapshot.usageFactValid = usageFactMatchesDaily(snapshot)
	if snapshot.receiptSlotID != "" {
		// work_worker has no direct content_reference SELECT grant; this is the read-only domain face.
		reference, err := contentref.NewRegistry(pool).Resolve(ctx, opts.org, snapshot.receiptSlotID)
		if err == nil {
			body, readErr := store.Get(ctx, opts.org, snapshot.receiptRef)
			if readErr != nil {
				return runSnapshot{}, codeError("receipt_document_unavailable")
			}
			snapshot.receiptReferenceMatches = verifyReceiptReference(reference, body, snapshot, opts, seed)
			if snapshot.receiptReferenceMatches {
				snapshot.receiptReferenceCount = 1
			}
		} else if !errors.Is(err, contentref.ErrNotFound) {
			return runSnapshot{}, codeError("content_reference_unavailable")
		}
	}
	return snapshot, nil
}

func verifyReceiptReference(reference contentref.Reference, body []byte, snapshot runSnapshot, opts options, seed seedResult) bool {
	bodyHash, err := canonical.BodyHash(body)
	if err != nil {
		return false
	}
	verified, err := receipt.Verify(body, receipt.Expectation{
		OrgID: opts.org, TaskID: seed.taskID, RunID: seed.runID,
		OperationID: snapshot.operationID, ReceiptHash: snapshot.receiptHash,
	})
	return err == nil && verified.Outcome == canonical.OutcomeSucceeded &&
		reference.Kind == contentref.KindReceipt && reference.OrgID == opts.org &&
		reference.RunID == seed.runID && reference.TaskID == seed.taskID &&
		reference.WriterKind == contentref.WriterEgress && reference.SlotState == contentref.SlotCommitted &&
		reference.ContentRef == snapshot.receiptRef && reference.ContentHash == bodyHash &&
		reference.Bytes == int64(len(body))
}

func waitForEvidence(
	ctx context.Context, pool *pgxpool.Pool, store content.Store, temporal *dispatch.Temporal,
	opts options, seed seedResult, baseline usageAmounts, fixture *fixtureProvider, reconciled bool,
) (runSnapshot, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return runSnapshot{}, codeError(sanitizeError(err))
		}
		status, err := temporal.DescribeWorkflowStatus(ctx, "run:"+seed.runID)
		if err != nil {
			return runSnapshot{}, codeError("temporal_status_failed")
		}
		snapshot, err := readSnapshot(ctx, pool, store, opts, seed, baseline)
		if err != nil {
			return runSnapshot{}, err
		}
		snapshot.temporalStatus = status
		snapshot.reconciled = reconciled
		if fixture != nil {
			snapshot.providerHits = fixture.Hits()
			snapshot.providerCanceled = fixture.Canceled()
		}
		if snapshot.modelOperationCount > 1 || snapshot.dispatchGateCount > 1 || snapshot.recoveryCount > 1 {
			return runSnapshot{}, codeError("evidence_cardinality_invalid")
		}
		if opts.fault == "receipt-loss" && !reconciled {
			if receiptLossReady(snapshot) {
				return snapshot, nil
			}
			if snapshot.runState == "succeeded" && status == "Completed" {
				return runSnapshot{}, codeError("receipt_loss_injection_required")
			}
			if snapshot.recoveryCount == 0 &&
				((snapshot.runState == "waiting" && snapshot.waitReason == "reconcile") ||
					snapshot.operationState == "unknown" || snapshot.operationState == "unresolved") {
				return runSnapshot{}, codeError("receipt_loss_injection_required")
			}
		}
		candidate := false
		switch opts.fault {
		case "success":
			candidate = snapshot.runState == "succeeded" && status == "Completed"
		case "timeout":
			candidate = timeoutObserved(snapshot) && (opts.mode != "fixture" || snapshot.providerCanceled == 1)
		case "receipt-loss":
			candidate = reconciled && snapshot.runState == "succeeded" && status == "Completed"
		}
		if candidate {
			if violation := evidenceViolation(opts.mode, opts.fault, snapshot); violation != "" {
				return runSnapshot{}, codeError(violation)
			}
			return snapshot, nil
		}
		if snapshot.runState == "failed" || snapshot.runState == "canceled" {
			return runSnapshot{}, codeError("unexpected_run_state")
		}
		if opts.fault == "success" && (snapshot.operationState == "unknown" || snapshot.operationState == "unresolved") {
			return runSnapshot{}, codeError("unexpected_unknown_operation")
		}
		if opts.fault == "timeout" && (snapshot.receiptCount != 0 || snapshot.recoveryCount != 0 ||
			snapshot.usageFactCount != 0 || snapshot.artifactCount != 0) {
			return runSnapshot{}, codeError("timeout_fault_not_observed")
		}
		select {
		case <-ctx.Done():
			return runSnapshot{}, codeError(sanitizeError(ctx.Err()))
		case <-ticker.C:
		}
	}
}

func receiptLossReady(snapshot runSnapshot) bool {
	if snapshot.recoveryCount != 1 || snapshot.dispatchGateCount != 1 ||
		(snapshot.gateState != "consumed" && snapshot.gateState != "receipt_recorded") {
		return false
	}
	if snapshot.runState == "waiting" && snapshot.waitReason == "reconcile" {
		return true
	}
	return snapshot.receiptCount == 0 && (snapshot.operationState == "unknown" || snapshot.operationState == "unresolved")
}

func timeoutObserved(snapshot runSnapshot) bool {
	if snapshot.modelOperationCount != 1 || snapshot.dispatchGateCount != 1 || snapshot.gateState != "consumed" ||
		snapshot.receiptCount != 0 || snapshot.recoveryCount != 0 || snapshot.usageFactCount != 0 ||
		snapshot.artifactCount != 0 || snapshot.artifactVersionCount != 0 {
		return false
	}
	if snapshot.runState == "waiting" {
		return snapshot.waitReason == "reconcile" && snapshot.temporalStatus == "Running"
	}
	return snapshot.runState == "failed" && (snapshot.temporalStatus == "Failed" || snapshot.temporalStatus == "Completed")
}

func usageUnchanged(snapshot runSnapshot) bool {
	return snapshot.usageDaily.rows == snapshot.baselineUsageDaily.rows &&
		snapshot.usageDaily.runs == snapshot.baselineUsageDaily.runs &&
		snapshot.usageDaily.input == snapshot.baselineUsageDaily.input &&
		snapshot.usageDaily.output == snapshot.baselineUsageDaily.output &&
		snapshot.usageDaily.cached == snapshot.baselineUsageDaily.cached
}

func usageFactMatchesDaily(snapshot runSnapshot) bool {
	if snapshot.usageFactCount != 1 || !snapshot.usageBindingValid || snapshot.usageDaily.rows < snapshot.baselineUsageDaily.rows {
		return false
	}
	switch snapshot.usageSource {
	case "unavailable":
		return !snapshot.usageCounted && !snapshot.factInput.Valid && !snapshot.factOutput.Valid &&
			!snapshot.factCached.Valid && usageUnchanged(snapshot)
	case "provider", "gateway_estimate":
		if !snapshot.usageCounted || !snapshot.factInput.Valid || !snapshot.factOutput.Valid || !snapshot.factCached.Valid ||
			snapshot.usageDaily.rows > snapshot.baselineUsageDaily.rows+1 ||
			snapshot.usageDaily.runs != snapshot.baselineUsageDaily.runs+1 {
			return false
		}
		input := snapshot.usageDaily.input - snapshot.baselineUsageDaily.input
		output := snapshot.usageDaily.output - snapshot.baselineUsageDaily.output
		cached := snapshot.usageDaily.cached - snapshot.baselineUsageDaily.cached
		return input >= 0 && output >= 0 && cached >= 0 &&
			input == snapshot.factInput.Int64 && output == snapshot.factOutput.Int64 &&
			cached == snapshot.factCached.Int64
	default:
		return false
	}
}

func evidenceViolation(mode, fault string, snapshot runSnapshot) string {
	if snapshot.modelOperationCount != 1 || !validUUID(snapshot.operationID) || snapshot.dispatchGateCount != 1 {
		return "evidence_cardinality_invalid"
	}
	if mode == "fixture" && snapshot.providerHits != 1 {
		return "provider_hit_count_invalid"
	}
	if fault == "timeout" {
		if mode == "fixture" && snapshot.providerCanceled != 1 {
			return "timeout_evidence_invalid"
		}
		if !timeoutObserved(snapshot) || snapshot.receiptReferenceCount != 0 || !usageUnchanged(snapshot) {
			return "timeout_evidence_invalid"
		}
		switch snapshot.operationState {
		case "dispatching", "unknown", "unresolved", "failed":
		default:
			return "timeout_evidence_invalid"
		}
		return ""
	}
	if snapshot.runState != "succeeded" || snapshot.temporalStatus != "Completed" ||
		snapshot.gateState != "receipt_recorded" || snapshot.receiptCount != 1 ||
		snapshot.receiptReferenceCount != 1 || !snapshot.receiptReferenceMatches || snapshot.receiptResult != "success" {
		return "success_evidence_invalid"
	}
	if fault == "success" {
		if snapshot.operationState != "succeeded" || snapshot.reconciled {
			return "success_evidence_invalid"
		}
	} else if !snapshot.reconciled || snapshot.recoveryCount != 1 ||
		(snapshot.operationState != "reconciled" && snapshot.operationState != "succeeded") {
		return "receipt_loss_evidence_invalid"
	}
	if snapshot.usageFactCount != 1 || !snapshot.usageFactValid ||
		snapshot.artifactCount != 1 || snapshot.artifactVersionCount != 1 ||
		snapshot.publishedArtifactCount != 1 || snapshot.publishedArtifactVersionCount != 1 {
		return "success_evidence_invalid"
	}
	return ""
}

func sanitizeError(err error) string {
	var coded *runnerError
	if errors.As(err, &coded) && coded != nil {
		return coded.code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "e2e_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "e2e_canceled"
	}
	return "e2e_internal_failure"
}
