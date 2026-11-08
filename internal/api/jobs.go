package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/jobs"
)

type jobHandler struct {
	reader     contracts.JobReader
	authorizer contracts.Authorizer
}

func NewJobHandler(reader contracts.JobReader, authorizer contracts.Authorizer, sessions Sessions) (http.Handler, error) {
	if reader == nil || authorizer == nil || sessions == nil {
		return nil, errors.New("job API requires reader, authorizer, and sessions")
	}
	h := &jobHandler{reader: reader, authorizer: authorizer}
	return sessions.RequireSessionWithError(http.HandlerFunc(h.serve), func(w http.ResponseWriter, _ *http.Request, err error) {
		if errors.Is(err, auth.ErrUnauthenticated) {
			WriteError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Sesi Anda berakhir. Silakan masuk kembali.")
			return
		}
		WriteError(w, http.StatusServiceUnavailable, "AUTH_UNAVAILABLE", "Layanan login sementara tidak tersedia.")
	}), nil
}

func (h *jobHandler) serve(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.CurrentUser(r)
	if !ok || actor == "" {
		WriteError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Sesi Anda berakhir. Silakan masuk kembali.")
		return
	}
	if r.URL.RawQuery != "" {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "Parameter query tidak didukung.")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/jobs/"), "/")
	if len(parts) < 1 || len(parts) > 2 || !validOpaqueID(parts[0]) || len(parts) == 2 && parts[1] != "attempts" {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "ID job tidak valid.")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	job, err := h.reader.GetJob(r.Context(), contracts.JobID(parts[0]))
	if errors.Is(err, jobs.ErrJobNotFound) {
		WriteError(w, http.StatusNotFound, "NOT_FOUND", "Data tidak ditemukan.")
		return
	}
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Layanan job sementara tidak tersedia.")
		return
	}
	if err := h.authorizer.RequireDatabaseAccess(r.Context(), actor, job.DatabaseID, contracts.ActionViewMigrationHistory); err != nil {
		if errors.Is(err, contracts.ErrForbidden) {
			WriteError(w, http.StatusNotFound, "NOT_FOUND", "Data tidak ditemukan.")
			return
		}
		WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Layanan job sementara tidak tersedia.")
		return
	}
	if len(parts) == 1 {
		job.ErrorCode = safeAttemptErrorCode(job.ErrorCode)
		if job.ErrorMessage != "" {
			job.ErrorMessage = "Operasi gagal. Periksa detail attempt untuk statusnya."
		}
		writeData(w, struct {
			Job contracts.JobSummary `json:"job"`
		}{job})
		return
	}
	attempts, err := h.reader.ListJobAttempts(r.Context(), job.JobID)
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Layanan job sementara tidak tersedia.")
		return
	}
	items := make([]jobAttemptResponse, 0, len(attempts))
	for _, attempt := range attempts {
		items = append(items, safeJobAttempt(attempt))
	}
	writeData(w, struct {
		Attempts []jobAttemptResponse `json:"attempts"`
	}{items})
}

func validOpaqueID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == ':') {
			return false
		}
	}
	return true
}

type jobAttemptResponse struct {
	AttemptID    contracts.AttemptID     `json:"attempt_id"`
	JobID        contracts.JobID         `json:"job_id"`
	ExecutionID  contracts.ExecutionID   `json:"execution_id"`
	AttemptNo    int                     `json:"attempt_no"`
	WorkerID     string                  `json:"worker_id"`
	Status       contracts.AttemptStatus `json:"status"`
	ErrorCode    string                  `json:"error_code"`
	ErrorMessage string                  `json:"error_message"`
	StartedAt    time.Time               `json:"started_at"`
	FinishedAt   *time.Time              `json:"finished_at,omitempty"`
}

func safeJobAttempt(attempt contracts.JobAttemptSummary) jobAttemptResponse {
	message := ""
	if attempt.ErrorMessage != "" {
		message = "Operasi gagal. Periksa log terotorisasi untuk detailnya."
	}
	return jobAttemptResponse{
		AttemptID: attempt.AttemptID, JobID: attempt.JobID, ExecutionID: attempt.ExecutionID,
		AttemptNo: attempt.AttemptNo, WorkerID: attempt.WorkerID, Status: attempt.Status,
		ErrorCode: safeAttemptErrorCode(attempt.ErrorCode), ErrorMessage: message,
		StartedAt: attempt.StartedAt, FinishedAt: attempt.FinishedAt,
	}
}
