package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/we-meet/work/internal/apierr"
	"github.com/we-meet/work/internal/content"
	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/deviceca"
	"github.com/we-meet/work/internal/host"
)

const (
	BootstrapPath = "/work/v1/bootstrap"

	permissionCreate = "work.task.create"
	permissionRead   = "work.artifact.read"
)

type BootstrapOrg struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	WorkSeat bool   `json:"work_seat"`
}

type Target struct {
	Kind    string `json:"kind"`
	Profile string `json:"profile"`
}

type Limits struct {
	MaxGoalChars       int `json:"max_goal_chars"`
	MaxBackgroundChars int `json:"max_background_chars"`
	MaxArtifactBytes   int `json:"max_artifact_bytes"`
	MaxActiveRuns      int `json:"max_active_runs"`
}

type BootstrapResponse struct {
	SubjectID              string       `json:"subject_id"`
	Org                    BootstrapOrg `json:"org"`
	Permissions            []string     `json:"permissions"`
	Phases                 []string     `json:"phases"`
	ExecutionTargets       []Target     `json:"execution_targets"`
	AllowedPermissionModes []string     `json:"allowed_permission_modes"`
	Limits                 Limits       `json:"limits"`
	CSRFToken              string       `json:"csrf_token"`
}

type bootstrapProjection struct {
	OrgName           string
	Role              string
	WorkSeat          bool
	AllowAutoReadonly bool
}

type domainError struct {
	code string
}

func (e *domainError) Error() string { return e.code }

type Server struct {
	pool           *pgxpool.Pool
	verifier       host.SessionVerifier
	bearer         host.BearerVerifier
	csrf           *CSRF
	content        content.Store
	logger         *log.Logger
	runtimeVersion string
	providerMaster []byte
	prober         ProviderProber
	deviceCA       *deviceca.CA
	metrics        *apiMetrics
	metricsOrgIDs  []string
	shutdown       chan struct{}
	shutdownOnce   sync.Once
}

// SetDeviceCA wires the certificate authority that issues the clientAuth device
// certificate at pairing confirm and at renewal (device-design §2.1 steps 3-4). It is
// optional in the same sense SetBearerVerifier is: without it the certificate face fails
// closed before any database write, because activating a device that can never hold a
// certificate would leave a row that cannot connect and cannot be re-paired.
func (s *Server) SetDeviceCA(ca *deviceca.CA) {
	s.deviceCA = ca
}

// SetBearerVerifier wires the desktop Bearer plane (control-design §1.1). It is
// optional: until the Host v3 access transport is configured the device face fails
// closed rather than falling back to the cookie plane, which must never satisfy a
// bearer-only check.
func (s *Server) SetBearerVerifier(v host.BearerVerifier) {
	s.bearer = v
}

// SetProviderMasterKey supplies the 32-byte key that seals a submitted provider API
// key before it reaches work.create_provider_credential. The same environment
// variable already feeds the content store and work-provider-setup, so the API and
// the CLI write one form. Without it the credential write endpoints fail closed as
// service_degraded rather than storing a plaintext-derived value they cannot decrypt.
func (s *Server) SetProviderMasterKey(key []byte) {
	if len(key) == 32 {
		s.providerMaster = key
	}
}

// BeginShutdown ends every task event stream. Those handlers only return when the
// client hangs up, and http.Server.Shutdown waits on active requests, so without
// this signal a single open EventSource turns a restart into a full drain window
// with the listener already closed.
func (s *Server) BeginShutdown() {
	s.shutdownOnce.Do(func() {
		close(s.shutdown)
	})
}

// SetRuntimeVersion records the deployment's real execution body on every
// submitted Run. The submitted value is what the runtime parent compares with
// its own WORK_RUNTIME_VERSION, so an unset value would make every execution
// fail closed.
func (s *Server) SetRuntimeVersion(version string) {
	if value := strings.TrimSpace(version); value != "" {
		s.runtimeVersion = value
	}
}

func (s *Server) executionRuntimeVersion() string {
	if s.runtimeVersion != "" {
		return s.runtimeVersion
	}
	return "r0a"
}

func NewServer(pool *pgxpool.Pool, verifier host.SessionVerifier, csrf *CSRF, logger *log.Logger) (*Server, error) {
	return NewServerWithContent(pool, verifier, csrf, nil, logger)
}

func NewServerWithContent(
	pool *pgxpool.Pool,
	verifier host.SessionVerifier,
	csrf *CSRF,
	store content.Store,
	logger *log.Logger,
) (*Server, error) {
	if pool == nil || verifier == nil || csrf == nil {
		return nil, errors.New("work api requires pool, Host verifier and CSRF")
	}
	if logger == nil {
		logger = log.Default()
	}
	return &Server{
		pool:     pool,
		verifier: verifier,
		csrf:     csrf,
		content:  store,
		logger:   logger,
		metrics:  newAPIMetrics(),
		shutdown: make(chan struct{}),
	}, nil
}

func (s *Server) SetMetricsOrgIDs(orgIDs []string) {
	seen := make(map[string]struct{}, len(orgIDs))
	for _, orgID := range orgIDs {
		if value := strings.TrimSpace(orgID); value != "" {
			seen[value] = struct{}{}
		}
	}
	s.metricsOrgIDs = s.metricsOrgIDs[:0]
	for orgID := range seen {
		s.metricsOrgIDs = append(s.metricsOrgIDs, orgID)
	}
	sort.Strings(s.metricsOrgIDs)
}

func (s *Server) HasMetricsOrgIDs() bool {
	return len(s.metricsOrgIDs) > 0
}

func (s *Server) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.metrics.runtimeMu.Lock()
		defer s.metrics.runtimeMu.Unlock()
		if err := s.collectRuntimeMetrics(r.Context()); err != nil {
			http.Error(w, "runtime metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		s.metrics.handler().ServeHTTP(w, r)
	})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET "+BootstrapPath, s.bootstrap)
	mux.HandleFunc("GET "+TasksPath, s.listTasks)
	mux.HandleFunc("GET "+InboxPath, s.listInbox)
	mux.HandleFunc("GET "+TaskPath, s.getTask)
	mux.HandleFunc("PATCH "+TaskPath, s.updateTask)
	mux.HandleFunc("DELETE "+TaskPath, s.deleteTask)
	mux.HandleFunc("POST "+TaskAcceptancesPath, s.createAcceptance)
	mux.HandleFunc("POST "+TaskRunsPath, s.retryTask)
	mux.HandleFunc("GET "+TaskEventsPath, s.streamTaskEvents)
	mux.HandleFunc("GET "+ArtifactVersionPath, s.getArtifactVersion)
	mux.HandleFunc("POST "+ArtifactVersionsPath, s.createArtifactVersion)
	mux.HandleFunc("GET "+ArtifactContentPath, s.getArtifactContent)
	mux.HandleFunc("GET "+TaskArtifactPath, s.getTaskArtifact)
	mux.HandleFunc("GET "+TaskArtifactVersionPath, s.getTaskArtifactVersion)
	mux.HandleFunc("GET "+TaskArtifactContentPath, s.getTaskArtifactContent)
	mux.HandleFunc("GET "+RunPath, s.getRun)
	mux.HandleFunc("GET "+RunOperationsPath, s.listOperations)
	mux.HandleFunc("POST "+RunCancelPath, s.cancelRun)
	mux.HandleFunc("POST "+InputsPath, s.createInput)
	mux.HandleFunc("GET "+TemplatesPath, s.listTemplates)
	mux.HandleFunc("POST "+TaskPreviewsPath, s.createPreview)
	mux.HandleFunc("POST "+LocalTaskPreviewsPath, s.createLocalTaskPreview)
	mux.HandleFunc("POST "+LocalTasksPath, s.submitLocalTask)
	mux.HandleFunc("POST "+TasksPath, s.createTask)
	mux.HandleFunc("GET "+ExecutionProfilePath, s.getExecutionProfile)
	mux.HandleFunc("GET "+ActiveExecutionProfilePath, s.getActiveExecutionProfile)
	mux.HandleFunc("GET "+AdminExecutionProfilesPath, s.adminListExecutionProfiles)
	mux.HandleFunc("POST "+AdminExecutionProfilesPath, s.adminPublishExecutionProfile)
	mux.HandleFunc("POST "+AdminExecutionProfileActivatePath, s.adminActivateExecutionProfile)
	mux.HandleFunc("POST "+AdminExecutionProfileRevokePath, s.adminRevokeExecutionProfile)
	mux.HandleFunc("POST "+DeviceModelBindingsPath, s.createDeviceModelBinding)
	mux.HandleFunc("POST "+DeviceModelBindingProbesPath, s.recordModelProfileProbe)
	mux.HandleFunc("POST "+DeviceModelBindingProbeRunsPath, s.submitConfigurationProbe)
	mux.HandleFunc("POST "+DeviceModelProbePreviewsPath, s.refreshDeviceModelProbePreview)
	mux.HandleFunc("GET "+DeviceModelProbePath, s.getDeviceModelProbe)
	mux.HandleFunc("GET "+AdminOverviewPath, s.adminOverview)
	mux.HandleFunc("GET "+AdminSeatsPath, s.adminSeats)
	mux.HandleFunc("GET "+AdminUsagePath, s.adminUsage)
	mux.HandleFunc("GET "+AdminProviderConfigPath, s.adminProviderConfig)
	mux.HandleFunc("PUT "+AdminProviderConfigPath, s.adminSetProviderConfig)
	mux.HandleFunc("POST "+AdminProviderConfigRevokePath, s.adminRevokeProviderConfig)
	mux.HandleFunc("POST "+AdminProviderCredentialsPath, s.createProviderCredential)
	mux.HandleFunc("POST "+AdminProviderCredentialRotatePath, s.rotateProviderCredential)
	mux.HandleFunc("POST "+AdminProviderCredentialRevokePath, s.revokeProviderCredential)
	mux.HandleFunc("GET "+AdminLocalPolicyPath, s.adminGetLocalPolicy)
	mux.HandleFunc("PATCH "+AdminLocalPolicyPath, s.adminSetLocalPolicy)
	mux.HandleFunc("POST "+AdminGovernanceEventCursorPath, s.adminAdvanceGovernanceCursor)
	// The /work/v2 group starts here: §1.4 declares every relative path in its table under
	// that prefix, so R0b's registered faces are added beneath it even though the shipped
	// R0a surface they sit beside lives under /work/v1.
	mux.HandleFunc("GET "+RunReconciliationsPath, s.getRunReconciliations)
	mux.HandleFunc("GET "+RunHistoryHandbackPath, s.getRunHistoryHandback)
	mux.HandleFunc("GET "+RunSupersedeBudgetsPath, s.getRunSupersedeBudgets)
	mux.HandleFunc("GET "+DevicesPath, s.listDevices)
	mux.HandleFunc("POST "+DevicePairingsPath, s.createDevicePairing)
	mux.HandleFunc("POST "+DevicePairingConfirmPath, s.confirmDevicePairing)
	mux.HandleFunc("POST "+DeviceSessionTicketsPath, s.mintDeviceSessionTicket)
	mux.HandleFunc("POST "+DeviceCertificateRenewalsPath, s.renewDeviceCertificate)
	mux.HandleFunc("POST "+DeviceCertificateRenewalConfirmPath, s.confirmDeviceCertificateRenewal)
	mux.HandleFunc("POST "+DeviceRevokePath, s.revokeDevice)
	mux.HandleFunc("GET "+DeviceIdentityPath, s.deviceIdentity)
	mux.HandleFunc("GET "+WorkspaceGrantsPath, s.listWorkspaceGrants)
	mux.HandleFunc("POST "+WorkspaceGrantsPath, s.registerWorkspaceGrant)
	mux.HandleFunc("POST "+WorkspaceGrantRevokePath, s.revokeWorkspaceGrant)
	mux.HandleFunc("GET "+ReadonlyGrantsPath, s.listReadonlyGrants)
	mux.HandleFunc("POST "+ReadonlyGrantRevokePath, s.revokeReadonlyGrant)
	mux.HandleFunc("GET "+ApprovalsPath, s.listApprovals)
	mux.HandleFunc("GET "+ApprovalDetailPath, s.getApproval)
	mux.HandleFunc("POST "+ApprovalDecisionPath, s.decideApproval)
	mux.HandleFunc("POST "+LocalArtifactVersionsPath, s.createLocalArtifactVersion)
	mux.HandleFunc("POST "+LocalTaskAcceptancesPath, s.createLocalAcceptance)
	mux.HandleFunc("POST "+WorkspaceRebindsPath, s.rebindRunWorkspace)
	mux.HandleFunc("GET "+MeUsagePath, s.meUsage)
	mux.HandleFunc("POST "+AdminAuditExportsPath, s.createAdminAuditExport)
	mux.HandleFunc("GET "+AdminAuditExportPath, s.getAdminAuditExport)
	mux.HandleFunc("POST "+AdminAuditExportTicketPath, s.issueAdminAuditExportTicket)
	mux.HandleFunc("GET "+AdminAuditExportContentPath, s.downloadAdminAuditExport)
	return s.metrics.middleware(mux)
}

func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	claims, correlationID, ok := s.authenticate(w, r)
	if !ok {
		return
	}

	view, err := s.loadBootstrap(r.Context(), claims)
	if err != nil {
		var domain *domainError
		if errors.As(err, &domain) {
			writeAPIError(w, correlationID, apierr.New(domain.code))
			return
		}
		apiError := apierr.FromDB(err)
		s.logInternal(correlationID, apiError)
		writeAPIError(w, correlationID, apiError)
		return
	}

	token, err := s.csrf.Issue(claims.SubjectID, claims.OrgID, claims.SessionRevision)
	if err != nil {
		s.logger.Printf("work api csrf issue failure correlation_id=%s", correlationID)
		writeAPIError(w, correlationID, apierr.New("service_degraded"))
		return
	}
	http.SetCookie(w, s.csrf.SetCookie(token))

	modes := []string{"ask_each"}
	if view.AllowAutoReadonly {
		modes = append(modes, "auto_readonly")
	}
	writeJSON(w, http.StatusOK, BootstrapResponse{
		SubjectID: claims.SubjectID,
		Org: BootstrapOrg{
			ID:       claims.OrgID,
			Name:     view.OrgName,
			Role:     view.Role,
			WorkSeat: view.WorkSeat,
		},
		Permissions:            []string{permissionCreate, permissionRead},
		Phases:                 []string{"R0a", "R0b"},
		ExecutionTargets:       []Target{{Kind: "cloud", Profile: "text-v1"}},
		AllowedPermissionModes: modes,
		Limits: Limits{
			MaxGoalChars:       2000,
			MaxBackgroundChars: 4000,
			MaxArtifactBytes:   262144,
			MaxActiveRuns:      1,
		},
		CSRFToken: token,
	})
}

func (s *Server) loadBootstrap(ctx context.Context, claims host.Claims) (bootstrapProjection, error) {
	var view bootstrapProjection
	err := workdb.WithWorkContext(ctx, s.pool,
		workdb.Identity{OrgID: claims.OrgID, SubjectID: claims.SubjectID},
		workdb.RoleAPI,
		workdb.Options{ReadOnly: true},
		func(tx pgx.Tx) error {
			var status string
			err := tx.QueryRow(ctx,
				`SELECT role, work_seat, status
				 FROM work.member
				 WHERE org_id = $1 AND subject_id = $2`,
				claims.OrgID, claims.SubjectID,
			).Scan(&view.Role, &view.WorkSeat, &status)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && (status != "active" || !view.WorkSeat)) {
				return &domainError{code: "work_seat_required"}
			}
			if err != nil {
				return err
			}

			var orgName *string
			if err := tx.QueryRow(ctx,
				`SELECT name FROM work.org WHERE id = $1`,
				claims.OrgID,
			).Scan(&orgName); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return &domainError{code: "work_seat_required"}
				}
				return err
			}
			if orgName != nil {
				view.OrgName = *orgName
			}

			err = tx.QueryRow(ctx,
				`SELECT allow_auto_readonly FROM work.org_policy WHERE org_id = $1`,
				claims.OrgID,
			).Scan(&view.AllowAutoReadonly)
			if errors.Is(err, pgx.ErrNoRows) {
				view.AllowAutoReadonly = false
				return nil
			}
			return err
		},
	)
	if err != nil {
		return bootstrapProjection{}, err
	}
	return view, nil
}

func hostFailure(err error) *apierr.Error {
	var hostErr *host.Error
	if errors.As(err, &hostErr) {
		switch hostErr.Code {
		case "session_invalid", "session_stale":
			return apierr.New("unauthorized")
		}
	}
	return apierr.New("service_degraded")
}

func writeAPIError(w http.ResponseWriter, correlationID string, err *apierr.Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.Status)
	_ = json.NewEncoder(w).Encode(err.Payload(correlationID))
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func sessionCookie(r *http.Request) (string, bool) {
	var values []string
	for _, cookie := range r.Cookies() {
		if cookie.Name == host.SessionCookieName {
			values = append(values, cookie.Value)
		}
	}
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", false
	}
	return values[0], true
}

func newCorrelationID() string {
	var body [16]byte
	if _, err := rand.Read(body[:]); err != nil {
		return "correlation-unavailable"
	}
	return hex.EncodeToString(body[:])
}

func (s *Server) logInternal(correlationID string, err *apierr.Error) {
	s.logger.Printf(
		"work api error correlation_id=%s code=%s internal=%s sqlstate=%s",
		correlationID, err.Code, err.InternalCode, err.SQLState,
	)
}
