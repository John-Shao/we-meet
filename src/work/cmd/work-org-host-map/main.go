package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/governance"
)

type options struct {
	command          string
	org              string
	hostOrg          string
	provenance       string
	expectedRevision int64
}

type verificationResult struct {
	Verification json.RawMessage          `json:"verification"`
	Bindings     []governance.HostBinding `json:"bindings"`
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv("WORK_DATABASE_URL"), os.Getenv("WORK_GOVERNANCE_ORGS"), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, databaseURL, governanceOrgs string, stdout io.Writer) error {
	opts, err := parseArgs(args)
	if err != nil {
		return err
	}
	var expectedOrgs []string
	if opts.command == "plan" || opts.command == "verify" {
		expectedOrgs, err = parseOrgInventory(governanceOrgs)
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(databaseURL) == "" {
		return errors.New("WORK_DATABASE_URL is required and must use the work_ops role")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := workdb.OpenPool(ctx, databaseURL, "work-org-host-map")
	if err != nil {
		return err
	}
	defer pool.Close()

	var result any
	switch opts.command {
	case "bind":
		hostOrgID := uuid.MustParse(opts.hostOrg)
		result, err = queryJSON(ctx, pool, `SELECT work.bind_host_org($1, $2, $3, $4)`,
			opts.org, hostOrgID.String(), opts.provenance, opts.expectedRevision)
	case "mark-unmapped":
		result, err = queryJSON(ctx, pool, `SELECT work.mark_host_org_unmapped($1, $2, $3)`,
			opts.org, opts.provenance, opts.expectedRevision)
	default:
		if opts.command == "plan" || opts.command == "verify" {
			result, err = planBindings(ctx, pool, expectedOrgs)
		} else {
			var bindings []governance.HostBinding
			bindings, err = listBindings(ctx, pool)
			if err == nil {
				result = struct {
					Bindings []governance.HostBinding `json:"bindings"`
				}{bindings}
			}
		}
	}
	if err != nil {
		return err
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		return err
	}
	if opts.command == "verify" {
		output := result.(verificationResult)
		var verification struct {
			Complete bool `json:"complete"`
		}
		if err := json.Unmarshal(output.Verification, &verification); err != nil {
			return err
		}
		if !verification.Complete {
			return errors.New("Work org Host binding verification is incomplete")
		}
	}
	return nil
}

type rowsQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func planBindings(ctx context.Context, pool *pgxpool.Pool, expectedOrgs []string) (verificationResult, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return verificationResult{}, fmt.Errorf("begin binding plan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	bindings, err := listBindings(ctx, tx)
	if err != nil {
		return verificationResult{}, err
	}
	verification, err := queryJSON(ctx, tx, `SELECT work.verify_host_org_bindings($1::text[])`, expectedOrgs)
	if err != nil {
		return verificationResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return verificationResult{}, fmt.Errorf("commit binding plan: %w", err)
	}
	return verificationResult{Verification: verification, Bindings: bindings}, nil
}

func listBindings(ctx context.Context, querier rowsQuerier) ([]governance.HostBinding, error) {
	rows, err := querier.Query(ctx, `
		SELECT work_org_id, host_org_id, governance_scope, provenance, revision
		FROM work.governance_host_bindings() ORDER BY work_org_id`)
	if err != nil {
		return nil, fmt.Errorf("list Host bindings: %w", err)
	}
	defer rows.Close()
	bindings := []governance.HostBinding{}
	for rows.Next() {
		var binding governance.HostBinding
		var hostOrgID sql.NullString
		if err := rows.Scan(&binding.WorkOrgID, &hostOrgID, &binding.Scope, &binding.Provenance, &binding.Revision); err != nil {
			return nil, fmt.Errorf("decode Host binding: %w", err)
		}
		if hostOrgID.Valid {
			parsed, err := uuid.Parse(hostOrgID.String)
			if err != nil {
				return nil, fmt.Errorf("invalid Host UUID: %w", err)
			}
			binding.HostOrgID = &parsed
		}
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read Host bindings: %w", err)
	}
	return bindings, nil
}

func queryJSON(ctx context.Context, pool poolQuerier, query string, args ...any) (json.RawMessage, error) {
	var payload []byte
	if err := pool.QueryRow(ctx, query, args...).Scan(&payload); err != nil {
		return nil, fmt.Errorf("operator query failed: %w", err)
	}
	if !json.Valid(payload) {
		return nil, errors.New("database returned invalid JSON")
	}
	return json.RawMessage(payload), nil
}

type poolQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type revisionFlag struct {
	value int64
	set   bool
}

func (r *revisionFlag) String() string { return fmt.Sprint(r.value) }
func (r *revisionFlag) Set(raw string) error {
	if r.set {
		return errors.New("--expected-revision may only be specified once")
	}
	var parsed int64
	if _, err := fmt.Sscan(raw, &parsed); err != nil || strings.TrimSpace(raw) == "" || fmt.Sprint(parsed) != raw {
		return errors.New("--expected-revision must be an integer")
	}
	if parsed < 1 {
		return errors.New("--expected-revision must be positive")
	}
	r.value = parsed
	r.set = true
	return nil
}

func parseArgs(args []string) (options, error) {
	opts := options{}
	if len(args) == 0 {
		return opts, errors.New("usage: work-org-host-map <list|plan|bind|mark-unmapped|verify> [flags]")
	}
	opts.command = args[0]
	switch opts.command {
	case "list", "plan", "bind", "mark-unmapped", "verify":
	default:
		return opts, fmt.Errorf("unknown subcommand %q", opts.command)
	}
	flags := flag.NewFlagSet(opts.command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&opts.org, "org", "", "Work organization id")
	flags.StringVar(&opts.hostOrg, "host-org", "", "Host organization UUID")
	flags.StringVar(&opts.provenance, "provenance", "", "operator change provenance/reference")
	var revision revisionFlag
	flags.Var(&revision, "expected-revision", "current binding revision")
	if err := flags.Parse(args[1:]); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected positional arguments: %s", strings.Join(flags.Args(), " "))
	}
	opts.expectedRevision = revision.value
	seen := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { seen[f.Name] = true })

	switch opts.command {
	case "bind":
		if err := requireText(&opts.org, "org", 128); err != nil {
			return opts, err
		}
		parsed, err := uuid.Parse(opts.hostOrg)
		if err != nil || parsed == uuid.Nil {
			return opts, errors.New("--host-org is required and must be a non-null UUID")
		}
		opts.hostOrg = parsed.String()
		if err := requireText(&opts.provenance, "provenance", 512); err != nil {
			return opts, err
		}
		if !revision.set {
			return opts, errors.New("--expected-revision is required")
		}
	case "mark-unmapped":
		if seen["host-org"] {
			return opts, errors.New("--host-org is not valid for mark-unmapped")
		}
		if err := requireText(&opts.org, "org", 128); err != nil {
			return opts, err
		}
		if err := requireText(&opts.provenance, "provenance", 512); err != nil {
			return opts, err
		}
		if !revision.set {
			return opts, errors.New("--expected-revision is required")
		}
	default:
		for name := range seen {
			return opts, fmt.Errorf("--%s is not valid for %s", name, opts.command)
		}
	}
	return opts, nil
}

func parseOrgInventory(raw string) ([]string, error) {
	orgs := strings.Fields(raw)
	if len(orgs) == 0 {
		return nil, errors.New("WORK_GOVERNANCE_ORGS is required for plan and verify")
	}
	seen := make(map[string]bool, len(orgs))
	for _, orgID := range orgs {
		if len(orgID) > 128 || strings.ContainsRune(orgID, '\x00') {
			return nil, errors.New("WORK_GOVERNANCE_ORGS contains an invalid Work organization id")
		}
		if seen[orgID] {
			return nil, fmt.Errorf("WORK_GOVERNANCE_ORGS contains duplicate Work organization id %q", orgID)
		}
		seen[orgID] = true
	}
	return orgs, nil
}

func requireText(value *string, name string, maxLen int) error {
	*value = strings.TrimSpace(*value)
	if *value == "" {
		return fmt.Errorf("--%s is required", name)
	}
	if len(*value) > maxLen || strings.ContainsRune(*value, '\x00') {
		return fmt.Errorf("--%s must be at most %d bytes and contain no NUL", name, maxLen)
	}
	return nil
}
