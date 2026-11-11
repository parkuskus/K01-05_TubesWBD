package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/contracts"
)

// getTestDatabaseDSNs returns platform and target DSNs if configured, or skips the test.
func getTestDatabaseDSNs(t *testing.T) (string, string) {
	t.Helper()
	platformDSN := strings.TrimSpace(os.Getenv("PLATFORM_TEST_DATABASE_URL"))
	if platformDSN == "" {
		platformDSN = strings.TrimSpace(os.Getenv("TEST_PLATFORM_DATABASE_URL"))
	}
	targetDSN := strings.TrimSpace(os.Getenv("TARGET_TEST_DATABASE_URL"))
	if platformDSN == "" || targetDSN == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL and TARGET_TEST_DATABASE_URL required for live PostgreSQL tests")
	}
	return platformDSN, targetDSN
}

// openIsolatedPlatformTestDB connects to the platform test database and sets up
// a unique isolated schema for migrations and queries to prevent cross-test contamination.
func openIsolatedPlatformTestDB(t *testing.T, dsn, prefix string) (*sql.DB, string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse platform dsn: %v", err)
	}
	adminDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = adminDB.Close() })

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatalf("rand suffix: %v", err)
	}
	schemaName := fmt.Sprintf("%s_%s_%d", prefix, hex.EncodeToString(suffix[:]), time.Now().UnixNano()%100000)
	quotedSchema := pgx.Identifier{schemaName}.Sanitize()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := adminDB.ExecContext(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatalf("create platform test schema %s: %v", schemaName, err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quotedSchema+" CASCADE")
	})

	scopedCfg := cfg.Copy()
	if scopedCfg.RuntimeParams == nil {
		scopedCfg.RuntimeParams = make(map[string]string)
	}
	scopedCfg.RuntimeParams["search_path"] = schemaName
	platformDB := stdlib.OpenDB(*scopedCfg)
	t.Cleanup(func() { _ = platformDB.Close() })

	if err := migrations.Apply(ctx, platformDB); err != nil {
		t.Fatalf("migrations.Apply on %s: %v", schemaName, err)
	}

	return platformDB, schemaName
}

// openRealTargetTestDB connects to the target test database and ensures its connection pool is ready.
func openRealTargetTestDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse target dsn: %v", err)
	}
	targetDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = targetDB.Close() })
	return targetDB
}

// realTargetConnProvider supplies real PostgreSQL connections pointing to targetDB.
type realTargetConnProvider struct {
	targetDB *sql.DB
	revision int64
}

func newRealTargetConnProvider(targetDB *sql.DB) *realTargetConnProvider {
	return &realTargetConnProvider{targetDB: targetDB, revision: 1}
}

func (p *realTargetConnProvider) AcquireExecutorConn(ctx context.Context, databaseID contracts.DatabaseID) (*sql.Conn, int64, error) {
	conn, err := p.targetDB.Conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	return conn, p.revision, nil
}

// seedApprovedPlatformExecutionPlan inserts user, connection, definition, review, and approved request
// records into the isolated platform schema, returning a verified contracts.ExecutionPlan ready for queue publishing.
func seedApprovedPlatformExecutionPlan(
	t *testing.T,
	ctx context.Context,
	platformDB *sql.DB,
	databaseID contracts.DatabaseID,
	version int64,
	mode contracts.ExecutionMode,
	direction contracts.OperationDirection,
	upSQL, downSQL string,
	expectedHead string,
	batchCfg contracts.BatchConfig,
) contracts.ExecutionPlan {
	t.Helper()

	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	idStr := hex.EncodeToString(suffix[:])

	var actorID, dbConnID, groupID, migDefID, policyVersion int64

	if err := platformDB.QueryRowContext(ctx, `INSERT INTO users(username,password_hash,is_platform_admin) VALUES($1,'hash',true) RETURNING id`, "user-"+idStr).Scan(&actorID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := platformDB.QueryRowContext(ctx, `INSERT INTO database_connections(name,host,port,database_name,username,ssl_mode,password_ciphertext) VALUES($1,'localhost',5432,'target','test','disable',$2) RETURNING id`, string(databaseID)+"-"+idStr, make([]byte, 29)).Scan(&dbConnID); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	if err := platformDB.QueryRowContext(ctx, `INSERT INTO groups(name) VALUES($1) RETURNING id`, "grp-"+idStr).Scan(&groupID); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if _, err := platformDB.ExecContext(ctx, `INSERT INTO group_memberships(group_id,user_id) VALUES($1,$2)`, groupID, actorID); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if _, err := platformDB.ExecContext(ctx, `UPDATE groups SET leader_user_id=$2 WHERE id=$1`, groupID, actorID); err != nil {
		t.Fatalf("seed leader: %v", err)
	}
	if err := platformDB.QueryRowContext(ctx, `SELECT version FROM platform_policy_version WHERE id=true`).Scan(&policyVersion); err != nil {
		t.Fatalf("read policy version: %v", err)
	}

	modeStr := "NORMAL"
	batchPlanJSON := "{}"
	if mode == contracts.ModeBatch {
		modeStr = "BATCH"
		rawBatchPlan, err := json.Marshal(map[string]any{
			"table_schema":       batchCfg.TableSchema,
			"table_name":         batchCfg.TableName,
			"primary_key_column": batchCfg.PrimaryKeyColumn,
			"scope_where":        batchCfg.ScopeWhere,
			"batch_size":         batchCfg.BatchSize,
		})
		if err != nil {
			t.Fatalf("marshal batch plan: %v", err)
		}
		batchPlanJSON = string(rawBatchPlan)
	}

	tx, err := platformDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed migration tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.QueryRowContext(ctx, `INSERT INTO migration_definitions(database_id,connection_revision,version,title,state,created_by) VALUES($1,1,$2,$3,'DRAFT',$4) RETURNING id`, dbConnID, version, "title-"+idStr, actorID).Scan(&migDefID); err != nil {
		t.Fatalf("seed definition: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO migration_revisions(migration_id,revision,up_sql,down_sql,irreversible,reason,mode,batch_plan,checksum) VALUES($1,1,$2,$3,false,'',$4,$5::jsonb,repeat('a',64))`, migDefID, upSQL, downSQL, modeStr, batchPlanJSON); err != nil {
		t.Fatalf("seed revision: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE migration_definitions SET state='IN_REVIEW' WHERE id=$1`, migDefID); err != nil {
		t.Fatalf("seed definition state: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed migration tx: %v", err)
	}

	var requestID int64
	dirStr := string(direction)
	if err := platformDB.QueryRowContext(ctx, `INSERT INTO operation_requests(database_id,migration_id,revision,direction,expected_head,connection_revision,policy_version,revision_checksum,checksum,status,review_round,created_by) VALUES($1,$2,1,$3,$4,1,$5,repeat('a',64),repeat('b',64),'APPROVED',1,$6) RETURNING id`, dbConnID, migDefID, dirStr, expectedHead, policyVersion, actorID).Scan(&requestID); err != nil {
		t.Fatalf("seed request: %v", err)
	}
	if _, err := platformDB.ExecContext(ctx, `INSERT INTO approval_requirements(request_id,group_id,leader_user_id,grant_level) VALUES($1,$2,$3,2)`, requestID, groupID, actorID); err != nil {
		t.Fatalf("seed approval req: %v", err)
	}
	if _, err := platformDB.ExecContext(ctx, `INSERT INTO approval_votes(request_id,review_round,group_id,migration_revision,checksum,actor_id,decision) VALUES($1,1,$2,1,repeat('b',64),$3,'APPROVE')`, requestID, groupID, actorID); err != nil {
		t.Fatalf("seed approval vote: %v", err)
	}

	plan := contracts.ExecutionPlan{
		RequestID:                contracts.OperationRequestID(fmt.Sprintf("%d", requestID)),
		ExecutionID:              contracts.ExecutionID("exec-" + idStr),
		MigrationID:              contracts.MigrationID(fmt.Sprintf("%d", migDefID)),
		RevisionID:               contracts.RevisionID(fmt.Sprintf("%d:1", migDefID)),
		Version:                  version,
		Direction:                direction,
		Mode:                     mode,
		ActorID:                  contracts.UserID(fmt.Sprintf("%d", actorID)),
		TargetDatabaseID:         contracts.DatabaseID(fmt.Sprintf("%d", dbConnID)),
		TargetConnectionRevision: 1,
		ExpectedActiveHead:       contracts.ExecutionID(expectedHead),
		PolicyVersion:            policyVersion,
		UpSQL:                    upSQL,
		DownSQL:                  downSQL,
		Batch:                    batchCfg,
	}
	plan.PlanChecksum = plan.ComputeChecksum()
	return plan
}

// targetDBName extracts the database path/name from a DSN string.
func targetDBName(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "target_test_a"
	}
	return strings.TrimPrefix(u.Path, "/")
}
