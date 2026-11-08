package legacy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const maxLegacySQLBytes = 1 << 20

type Status string

const (
	StatusDraft   Status = "DRAFT"
	StatusApplied Status = "APPLIED"
	StatusFailed  Status = "FAILED"
)

var ErrInconsistentHistory = errors.New("legacy migration history is inconsistent")

type Row struct {
	ID           int64
	Version      int64
	Title        string
	SQLText      string
	Status       Status
	CreatedBy    string
	ExecutedBy   string
	ErrorMessage string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	ExecutedAt   *time.Time
}

// ValidateRows accepts a complete M1 timeline whose APPLIED rows form a
// contiguous prefix; unresolved DRAFT/FAILED rows may only follow that prefix.
func ValidateRows(rows []Row) error {
	byVersion := make(map[int64]Row, len(rows))
	maxVersion, maxApplied := int64(0), int64(0)
	for _, row := range rows {
		if row.ID <= 0 || row.Version <= 0 || strings.TrimSpace(row.SQLText) == "" || len(row.SQLText) > maxLegacySQLBytes {
			return fmt.Errorf("%w: invalid row %d", ErrInconsistentHistory, row.ID)
		}
		if _, exists := byVersion[row.Version]; exists {
			return fmt.Errorf("%w: duplicate version %d", ErrInconsistentHistory, row.Version)
		}
		switch row.Status {
		case StatusDraft, StatusFailed:
		case StatusApplied:
			if row.ExecutedAt == nil {
				return fmt.Errorf("%w: APPLIED version %d has no execution time", ErrInconsistentHistory, row.Version)
			}
			if row.Version > maxApplied {
				maxApplied = row.Version
			}
		default:
			return fmt.Errorf("%w: unsupported status at version %d", ErrInconsistentHistory, row.Version)
		}
		byVersion[row.Version] = row
		if row.Version > maxVersion {
			maxVersion = row.Version
		}
	}
	for version := int64(1); version <= maxVersion; version++ {
		row, exists := byVersion[version]
		if !exists || version <= maxApplied && row.Status != StatusApplied {
			return fmt.Errorf("%w: invalid version chain at %d", ErrInconsistentHistory, version)
		}
	}
	return nil
}

func SourceChecksum(row Row) string {
	data, _ := json.Marshal(row)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func ExecutionID(databaseID string, rowID int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("m1:%s:%d", databaseID, rowID)))
	return "legacy-" + hex.EncodeToString(sum[:16])
}
