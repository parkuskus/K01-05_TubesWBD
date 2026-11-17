package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"if3110.local/db-platform/internal/contracts"
	"if3110.local/db-platform/internal/execution"
	"if3110.local/db-platform/internal/jobs"
)

// This plaintext PostgreSQL proxy is test-only. It forwards authentication and
// query traffic, then drops the first COMMIT response after the server commits.
// Offline mode refuses all subsequent connections until the test restores it.
type commitResponseProxy struct {
	listener net.Listener
	backend  string
	armed    atomic.Bool
	offline  atomic.Bool
	dropped  chan struct{}
	mu       sync.Mutex
	conns    map[net.Conn]bool
	wg       sync.WaitGroup
}

func newCommitResponseProxy(t *testing.T, backend string) *commitResponseProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &commitResponseProxy{listener: listener, backend: backend, dropped: make(chan struct{}), conns: map[net.Conn]bool{}}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func() { defer p.wg.Done(); p.relay(client) }()
		}
	}()
	t.Cleanup(func() {
		p.offline.Store(true)
		_ = p.listener.Close()
		p.mu.Lock()
		for conn := range p.conns {
			_ = conn.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *commitResponseProxy) relay(client net.Conn) {
	defer client.Close()
	if p.offline.Load() {
		return
	}
	server, err := net.DialTimeout("tcp", p.backend, time.Second)
	if err != nil {
		return
	}
	defer server.Close()
	p.mu.Lock()
	p.conns[client], p.conns[server] = true, true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.conns, client)
		delete(p.conns, server)
		p.mu.Unlock()
	}()
	copyDone := make(chan struct{})
	go func() { _, _ = io.Copy(server, client); _ = server.Close(); close(copyDone) }()
	defer func() { _ = client.Close(); _ = server.Close(); <-copyDone }()
	frontend := pgproto3.NewFrontend(server, client)
	for {
		message, err := frontend.Receive()
		if err != nil {
			return
		}
		if complete, ok := message.(*pgproto3.CommandComplete); ok && string(complete.CommandTag) == "COMMIT" && p.armed.CompareAndSwap(true, false) {
			p.offline.Store(true)
			close(p.dropped)
			return
		}
		encoded, err := message.Encode(nil)
		if err != nil {
			return
		}
		if _, err := client.Write(encoded); err != nil {
			return
		}
	}
}

func TestPostgresWorkerProcessLosesCommitResponseAndTargetReturns(t *testing.T) {
	f := newProcessFixture(t)
	proxy := newCommitResponseProxy(t, net.JoinHostPort(f.targetConfig.Host, strconv.Itoa(int(f.targetConfig.Port))))
	f.input.Host = "127.0.0.1"
	f.input.Port = proxy.listener.Addr().(*net.TCPAddr).Port
	f.input.Password = nil
	if _, err := f.manager.Update(f.ctx, f.actor, f.connection.ID, f.input); err != nil {
		t.Fatal(err)
	}
	f.store = jobs.NewPostgresJobStore(f.db).WithDefaultMaxRetries(0)
	job := f.publish(contracts.ModeNormal, 1, "")
	if job.MaxRetries != 0 {
		t.Fatal("fixture must exercise persisted retry budget zero")
	}
	proxy.armed.Store(true)
	first := f.startWorker("0") // An unresolved commit must survive retry budget 0.
	select {
	case <-proxy.dropped:
	case <-f.ctx.Done():
		t.Fatal("proxy never observed target COMMIT response")
	}
	f.wait("UNKNOWN after lost COMMIT response", func() (bool, error) {
		current, err := f.store.GetByID(f.ctx, job.ID)
		if current.Status == contracts.JobStatusFailed {
			return false, fmt.Errorf("unresolved commit became FAILED (%s)", current.LastErrorCode)
		}
		return current.Status == contracts.JobStatusUnknown, err
	})
	_, found, err := execution.LookupCommitProof(f.ctx, f.target, job.ExecutionID, execution.CommitPhaseNormal, 0)
	if err != nil || !found {
		t.Fatalf("COMMIT response was lost without durable target proof: found=%t error=%v", found, err)
	}
	// Create a legitimate successor from direct read-only target evidence while
	// the worker's registered TCP path remains unavailable.
	successor := f.publish(contracts.ModeNormal, 10, job.ExecutionID)
	f.wait("recovery attempted while target offline", func() (bool, error) {
		var attempts int
		err := f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM job_attempts WHERE job_id=$1 AND finished_at IS NOT NULL`, job.ID).Scan(&attempts)
		return attempts >= 2, err
	})
	first.kill(t)
	current, err := f.store.GetByID(f.ctx, job.ID)
	if err != nil || current.Status != contracts.JobStatusUnknown || current.CompletedAt != nil || current.LastErrorCode != "COMMIT_OUTCOME_UNKNOWN" {
		t.Fatalf("unresolved commit became terminal during outage: %+v, %v", current, err)
	}
	gate, exists, err := execution.NewPostgresGateStore(f.db).GetGate(f.ctx, f.connection.ID)
	if err != nil || !exists || gate.Reason != contracts.GateReasonUnknown || gate.ExecutionID != job.ExecutionID {
		t.Fatalf("UNKNOWN gate not preserved: %+v, exists=%t error=%v", gate, exists, err)
	}
	following, err := f.store.GetByID(f.ctx, successor.ID)
	if err != nil || following.Status != contracts.JobStatusPending {
		t.Fatalf("successor escaped UNKNOWN gate: %+v, %v", following, err)
	}
	var correct int
	if err := f.target.QueryRowContext(f.ctx, "SELECT count(*) FROM "+f.table+" WHERE value=1").Scan(&correct); err != nil || correct != 5 {
		t.Fatalf("unexpected data during outage: correct=%d error=%v", correct, err)
	}
	proxy.offline.Store(false)
	f.startWorker("0")
	f.wait("original job reconciled after restart", func() (bool, error) {
		original, err := f.store.GetByID(f.ctx, job.ID)
		return original.Status == contracts.JobStatusSuccess, err
	})
	f.assertCommitted(successor, 11)
	if _, exists, err := execution.NewPostgresGateStore(f.db).GetGate(context.Background(), f.connection.ID); err != nil || exists {
		t.Fatalf("UNKNOWN gate remained after proof reconciliation: exists=%t error=%v", exists, err)
	}
}
