package database

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestPostgresConnectionMutationMatrix(t *testing.T) {
	// Storage-state fixtures deliberately have no definition FK. Guards must
	// protect durable jobs/gates themselves, including restored legacy records.
	for _, state := range []string{"PENDING", "RUNNING", "RETRY_WAIT", "BLOCKED", "PARTIAL", "PARTIALLY_REVERTED", "UNKNOWN", "gate:PARTIAL", "gate:PARTIALLY_REVERTED", "gate:UNKNOWN"} {
		t.Run(state, func(t *testing.T) {
			db, _, _ := integrationDatabase(t, "PLATFORM_TEST_DATABASE_URL")
			manager := integrationManager(t, db)
			ctx := context.Background()
			input := validInput()
			connection, err := manager.Create(ctx, "admin", input)
			if err != nil {
				t.Fatal(err)
			}
			if len(state) > 5 && state[:5] == "gate:" {
				_, err = db.ExecContext(ctx, `INSERT INTO database_execution_gates(database_id,execution_id,job_id,reason) VALUES($1,'origin','job',$2)`, connection.ID, state[5:])
			} else {
				_, err = db.ExecContext(ctx, `INSERT INTO jobs(id,request_id,execution_id,database_id,direction,mode,status,actor_id,idempotency_key,idempotency_hash,plan_payload)
					VALUES('job','request','origin',$1,'APPLY','BATCH',$2,'actor','key',repeat('a',64),'{}')`, connection.ID, state)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := manager.store.get(ctx, connection.ID)
			if err != nil {
				t.Fatal(err)
			}
			var policyBefore, policyAfter int64
			if err := db.QueryRowContext(ctx, `SELECT version FROM platform_policy_version`).Scan(&policyBefore); err != nil {
				t.Fatal(err)
			}
			input.Name, input.Password = "Renamed", nil
			if _, err := manager.Update(ctx, "admin", connection.ID, input); err != nil {
				t.Fatal(err)
			}
			renamed, err := manager.store.get(ctx, connection.ID)
			if err != nil || renamed.revision != before.revision || !bytes.Equal(renamed.ciphertext, before.ciphertext) {
				t.Fatal("rename changed target revision or credentials", err)
			}
			if err := db.QueryRowContext(ctx, `SELECT version FROM platform_policy_version`).Scan(&policyAfter); err != nil || policyAfter <= policyBefore {
				t.Fatal("rename did not invalidate the old policy snapshot", err)
			}
			input.Password = stringPointer("rotated-fixture-password")
			if _, err := manager.Update(ctx, "admin", connection.ID, input); err != nil {
				t.Fatal(err)
			}
			rotated, err := manager.store.get(ctx, connection.ID)
			if err != nil || rotated.revision != before.revision+1 || bytes.Equal(rotated.ciphertext, before.ciphertext) {
				t.Fatal("credential replacement did not advance revision", err)
			}
			for _, field := range []string{"host", "port", "database"} {
				changed := input
				changed.Password = nil
				switch field {
				case "host":
					changed.Host = "another-target"
				case "port":
					changed.Port++
				case "database":
					changed.Database = "another_test"
				}
				if _, err := manager.Update(ctx, "admin", connection.ID, changed); !errors.Is(err, ErrConflict) {
					t.Fatalf("repoint %s with %s: %v", field, state, err)
				}
			}
			if err := manager.Delete(ctx, "admin", connection.ID); !errors.Is(err, ErrInUse) {
				t.Fatalf("delete with %s: %v", state, err)
			}
			after, err := manager.store.get(ctx, connection.ID)
			if err != nil || after.Connection != rotated.Connection || after.revision != rotated.revision || !bytes.Equal(after.ciphertext, rotated.ciphertext) {
				t.Fatal("rejected repoint/delete changed the connection", err)
			}
			var count int
			if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM jobs WHERE database_id=$1::text)+(SELECT count(*) FROM database_execution_gates WHERE database_id=$1::text)`, connection.ID).Scan(&count); err != nil || count != 1 {
				t.Fatal("connection mutation lost the job/gate", err)
			}
		})
	}
}

func TestPostgresTerminalLegacyJobsPermitConnectionChange(t *testing.T) {
	for _, status := range []string{"SUCCESS", "FAILED"} {
		t.Run(status, func(t *testing.T) {
			db, _, _ := integrationDatabase(t, "PLATFORM_TEST_DATABASE_URL")
			manager := integrationManager(t, db)
			ctx := context.Background()
			input := validInput()
			connection, err := manager.Create(ctx, "admin", input)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO jobs(id,request_id,execution_id,database_id,direction,mode,status,actor_id,idempotency_key,idempotency_hash,plan_payload,completed_at)
				VALUES('terminal-job','terminal-request','terminal-execution',$1,'APPLY','NORMAL',$2,'actor','key',repeat('b',64),'{}',NOW())`, connection.ID, status); err != nil {
				t.Fatal(err)
			}
			input.Host, input.Password = "replacement-target", nil
			if _, err := manager.Update(ctx, "admin", connection.ID, input); err != nil {
				t.Fatal(err)
			}
			if err := manager.Delete(ctx, "admin", connection.ID); err != nil {
				t.Fatal(err)
			}
			var jobs int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE database_id=$1::text`, connection.ID).Scan(&jobs); err != nil || jobs != 1 {
				t.Fatal("deletion lost the terminal legacy job", err)
			}
		})
	}
}
