import { readFileSync } from "node:fs";
import { QueryClient, QueryClientProvider, focusManager } from "@tanstack/react-query";
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { AuthProvider, useAuth } from "@/components/auth-provider";
import { MigrationEditor } from "@/components/migration-editor";
import { OperationWorkspace } from "@/components/operation-workspace";
import { JobWorkspace } from "@/components/job-workspace";
import type { Job, HistoryPage } from "@/lib/api/migrations";
import { LiveSession, origin, userPassword } from "./live-session";

const push = vi.fn();
const replace = vi.fn();
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push, replace }),
  useSearchParams: () => new URLSearchParams(),
}));
type RecoveryCase = {
  database_id: string;
  migration_id: string;
  partial_job_id: string;
  recovery_job_id?: string;
  origin_execution_id: string;
  baseline_head: string;
};
function manifest<T>(name: string): T {
  const path = process.env[name];
  if (!path) throw new Error(`Set ${name} to the freshly seeded acceptance manifest.`);
  return JSON.parse(readFileSync(path, "utf8")) as T;
}
const fixture = manifest<{
  origin: string;
  database_id: string;
  review_id: string;
  review_migration_id: string;
  users: Record<string, string>;
}>("F10_ACCEPTANCE_FIXTURE");
const recovery = manifest<Record<"resume" | "compensate" | "corrective", RecoveryCase>>(
  "F10_ACCEPTANCE_RECOVERY_FIXTURE",
);
const failedForward = manifest<{
  origin: string;
  database_id: string;
  migration_id: string;
  failed_job_id: string;
  failed_execution_id: string;
  baseline_head: string;
}>("F10_ACCEPTANCE_FORWARD_FIXTURE");
const numericID = (value: unknown) => typeof value === "string" && /^[1-9]\d{0,18}$/.test(value);
const opaqueID = (value: unknown) =>
  typeof value === "string" && /^[a-zA-Z0-9_:-]{1,128}$/.test(value);
if (
  fixture.origin !== origin ||
  failedForward.origin !== origin ||
  ![failedForward.database_id, failedForward.migration_id].every(numericID) ||
  ![
    failedForward.failed_job_id,
    failedForward.failed_execution_id,
    failedForward.baseline_head,
  ].every(opaqueID) ||
  ![fixture.database_id, fixture.review_id, fixture.review_migration_id].every(numericID) ||
  Object.entries(fixture.users).some(
    ([name, id]) => !["F10Editor", "F10Viewer", "F10NoGrant"].includes(name) || !numericID(id),
  ) ||
  Object.values(recovery).length !== 3 ||
  Object.values(recovery).some(
    (item) =>
      ![item.database_id, item.migration_id].every(numericID) ||
      ![
        item.partial_job_id,
        item.origin_execution_id,
        item.baseline_head,
        ...(item.recovery_job_id ? [item.recovery_job_id] : []),
      ].every(opaqueID),
  )
) {
  throw new Error("Acceptance manifests must describe the explicitly configured F10 stack.");
}
let session: LiveSession;
let client: QueryClient;
const user = userEvent.setup();

function Ready({ children }: { children: ReactNode }) {
  return useAuth().status === "authenticated" ? children : <p>Waiting for fixture session</p>;
}
function reset() {
  cleanup();
  client?.clear();
  push.mockClear();
  replace.mockClear();
}
function mount(children: ReactNode) {
  reset();
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <AuthProvider>
        <Ready>{children}</Ready>
      </AuthProvider>
    </QueryClientProvider>,
  );
}
async function actor(name = "F10Admin") {
  reset();
  session = await new LiveSession().login(name, name === "F10Admin" ? undefined : userPassword);
}
beforeAll(() => focusManager.setFocused(true));
beforeEach(async () => {
  await actor();
  vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) =>
    session.forward(String(input), init),
  );
});
afterEach(() => {
  reset();
  vi.unstubAllGlobals();
});

async function route(kind: "operation-requests" | "jobs") {
  await waitFor(() =>
    expect(push).toHaveBeenCalledWith(expect.stringMatching(new RegExp(`^/${kind}/`))),
  );
  return String(push.mock.calls.at(-1)![0]).split("/").at(-1)!;
}
async function review(
  database: string,
  migration: string,
  direction: "Apply" | "Rollback" | "Forward",
) {
  mount(<MigrationEditor id={database} migrationId={migration} />);
  if (direction === "Apply") {
    await user.click(await screen.findByRole("button", { name: "Validasi revisi tersimpan" }));
    await screen.findByText("Validasi lolos");
  }
  await user.click(await screen.findByRole("button", { name: `Ajukan ${direction} untuk review` }));
  await user.click(screen.getByRole("button", { name: "Ajukan review" }));
  return route("operation-requests");
}
async function approveAndExecute(id: string, status: "SUCCESS" | "FAILED" = "SUCCESS") {
  const { request } = await session.call<{
    request: { requirements: { leader_user_id: string; group_name: string }[] };
  }>("GET", `/operation-requests/${id}`);
  expect(request.requirements).toHaveLength(2);
  for (const requirement of request.requirements) {
    const name = Object.keys(fixture.users).find(
      (name) => fixture.users[name] === requirement.leader_user_id,
    );
    if (!name) throw new Error("Unexpected approval leader outside the synthetic fixture.");
    await actor(name);
    mount(<OperationWorkspace id={id} />);
    expect(screen.queryByRole("button", { name: "Masukkan ke antrean" })).toBeNull();
    await user.click(await screen.findByRole("button", { name: /^Setujui untuk / }));
    await user.click(screen.getByRole("button", { name: "Setujui plan" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await screen.findByRole("row", { name: new RegExp(`${requirement.group_name}.*Disetujui`) });
  }
  await actor();
  mount(<OperationWorkspace id={id} />);
  await user.click(await screen.findByRole("button", { name: "Masukkan ke antrean" }));
  await user.click(screen.getByRole("button", { name: "Antrekan job" }));
  const jobID = await route("jobs");
  mount(<JobWorkspace id={jobID} />);
  // No manual refresh: the actual monitor must reach terminal success itself.
  await screen.findByText(status === "SUCCESS" ? "Berhasil" : "Gagal", {}, { timeout: 45000 });
  const { job } = await session.call<{ job: Job }>("GET", `/jobs/${jobID}`);
  expect(job.status).toBe(status);
  return job;
}
async function values(database: string) {
  const { page } = await session.call<{ page: { columns: string[]; rows: { text: string }[][] } }>(
    "GET",
    `/databases/${database}/data?schema=public&table=f10_recovery_items&page=1`,
  );
  expect(page.rows).toHaveLength(5);
  return page.rows.map((row) => Number(row[page.columns.indexOf("value")].text));
}
async function head(database: string) {
  return (
    await session.call<HistoryPage>("GET", `/databases/${database}/history?hide_rollback=false`)
  ).active_head;
}

it("uses both real leader forms, queue and monitor for apply, rollback and forward", async () => {
  // Mark an old policy snapshot stale before creating a fresh review round.
  const { request } = await session.call<{
    request: {
      requirements: { group_id: string; leader_user_id: string }[];
      revision: number;
      review_round: number;
      checksum: string;
      status: string;
    };
  }>("GET", `/operation-requests/${fixture.review_id}`);
  if (request.status === "PENDING_REVIEW") {
    const leader = request.requirements[0];
    const name = Object.keys(fixture.users).find(
      (name) => fixture.users[name] === leader.leader_user_id,
    )!;
    const oldLeader = await new LiveSession().login(name, userPassword);
    try {
      await oldLeader.call("POST", `/operation-requests/${fixture.review_id}/approvals`, {
        group_id: leader.group_id,
        migration_revision: request.revision,
        review_round: request.review_round,
        checksum: request.checksum,
      });
    } catch (error) {
      // The preceding CRUD suite may invalidate this seeded policy snapshot.
      if (!(error instanceof Error && "status" in error && error.status === 409)) throw error;
    }
  }
  const applied = await approveAndExecute(
    await review(fixture.database_id, fixture.review_migration_id, "Apply"),
  );
  expect(applied.direction).toBe("APPLY");
  const rolled = await approveAndExecute(
    await review(fixture.database_id, fixture.review_migration_id, "Rollback"),
  );
  expect(rolled.direction).toBe("ROLLBACK");
  const forwarded = await approveAndExecute(
    await review(fixture.database_id, fixture.review_migration_id, "Forward"),
  );
  expect(forwarded.direction).toBe("FORWARD");
  expect(forwarded.execution_id).not.toBe(applied.execution_id);
});

it("resumes the original frozen scope without repeating committed increments", async () => {
  const item = recovery.resume;
  mount(<JobWorkspace id={item.partial_job_id} />);
  await user.click(await screen.findByRole("button", { name: "Ajukan lanjutkan" }));
  await user.click(screen.getByRole("button", { name: "Ajukan review pemulihan" }));
  const requestID = await route("operation-requests");
  const { request } = await session.call<{ request: { origin_execution_id: string } }>(
    "GET",
    `/operation-requests/${requestID}`,
  );
  expect(request.origin_execution_id).toBe(item.origin_execution_id);
  const job = await approveAndExecute(requestID);
  expect(job.committed_rows).toBe(5);
  expect(await values(item.database_id)).toEqual([1, 1, 1, 1, 1]);
  expect((await head(item.database_id)).unresolved_reason).toBe("");
});

it("continues partially reverted compensation from its reverse checkpoint", async () => {
  const item = recovery.compensate;
  mount(<JobWorkspace id={item.recovery_job_id!} />);
  await screen.findByText("Sebagian dibatalkan");
  expect(screen.queryByRole("button", { name: "Ajukan lanjutkan" })).toBeNull();
  await user.click(await screen.findByRole("button", { name: "Ajukan lanjutkan kompensasi" }));
  await user.click(screen.getByRole("button", { name: "Ajukan review pemulihan" }));
  await approveAndExecute(await route("operation-requests"));
  expect(await values(item.database_id)).toEqual([0, 0, 0, 0, 0]);
  expect((await head(item.database_id)).execution_id).toBe(item.baseline_head);
  expect((await head(item.database_id)).unresolved_reason).toBe("");
});

it("rejects unsafe compensation and submits a new reviewed corrective migration bound to the origin", async () => {
  const item = recovery.corrective;
  mount(<JobWorkspace id={item.recovery_job_id!} />);
  await screen.findByText(/Kompensasi tidak aman karena data telah berubah/);
  expect(await values(item.database_id)).toContain(99);
  mount(<MigrationEditor id={item.database_id} />);
  await user.type(
    await screen.findByLabelText("Judul migration"),
    "F10 reviewed corrective recovery",
  );
  await user.type(screen.getByLabelText("SQL up"), "UPDATE public.f10_recovery_items SET value=0;");
  await user.click(screen.getByLabelText("Irreversible"));
  await user.type(
    screen.getByLabelText("Alasan irreversible"),
    "External application values cannot be reconstructed automatically.",
  );
  await user.click(screen.getByRole("button", { name: "Simpan draft" }));
  await waitFor(() => expect(replace).toHaveBeenCalled());
  const migrationID = String(replace.mock.calls.at(-1)![0]).split("/").at(-1)!;
  const requestID = await review(item.database_id, migrationID, "Apply");
  const { request } = await session.call<{ request: { origin_execution_id: string } }>(
    "GET",
    `/operation-requests/${requestID}`,
  );
  expect(request.origin_execution_id).toBe(item.origin_execution_id);
  const job = await approveAndExecute(requestID);
  expect(await values(item.database_id)).toEqual([0, 0, 0, 0, 0]);
  const state = await head(item.database_id);
  expect(state.execution_id).toBe(job.execution_id);
  expect(state.unresolved_reason).toBe("");
  const { attempts } = await session.call<{ attempts: { error_code: string }[] }>(
    "GET",
    `/jobs/${item.recovery_job_id}/attempts`,
  );
  expect(attempts.some((attempt) => attempt.error_code === "UNSAFE_BATCH_COMPENSATION")).toBe(true);
});

it("reviews a failed Forward with unchanged SQL, preserves failed history after rollback, and applies a replacement", async () => {
  const db = failedForward.database_id;
  const initial = await session.call<HistoryPage>("GET", `/databases/${db}/history`);
  const failure = initial.events.find(
    (event) => event.execution_id === failedForward.failed_execution_id,
  )!;
  expect(failure.status).toBe("FAILED");
  expect(initial.failed_forward_origins?.[failedForward.migration_id]).toBe(failure.execution_id);
  mount(<MigrationEditor id={db} migrationId={failedForward.migration_id} />);
  await screen.findByRole("link", { name: "buat migration pengganti" });
  expect((screen.getByLabelText("SQL up asli") as HTMLTextAreaElement).readOnly).toBe(true);
  const forwardRequest = await review(db, failedForward.migration_id, "Forward");
  const { request } = await session.call<{ request: { origin_execution_id: string } }>(
    "GET",
    `/operation-requests/${forwardRequest}`,
  );
  expect(request.origin_execution_id).toBe(failure.execution_id);
  const forwarded = await approveAndExecute(forwardRequest);
  expect(forwarded.execution_id).not.toBe(failure.execution_id);
  const all = await session.call<HistoryPage>("GET", `/databases/${db}/history`);
  expect(
    all.events.find((event) => event.execution_id === forwarded.execution_id)!.executed_sql,
  ).toBe(failure.executed_sql);
  expect(all.events.find((event) => event.execution_id === failure.execution_id)).toEqual(failure);
  await approveAndExecute(await review(db, failedForward.migration_id, "Rollback"));
  const hidden = await session.call<HistoryPage>(
    "GET",
    `/databases/${db}/history?hide_rollback=true`,
  );
  expect(hidden.active_head.execution_id).toBe(failedForward.baseline_head);
  expect(hidden.events.some((event) => event.execution_id === forwarded.execution_id)).toBe(false);
  expect(hidden.events.find((event) => event.execution_id === failure.execution_id)).toEqual(
    failure,
  );
  await approveAndExecute(await review(db, failedForward.migration_id, "Forward"));

  async function save(title: string, up: string, down: string) {
    mount(<MigrationEditor id={db} />);
    await user.type(await screen.findByLabelText("Judul migration"), title);
    await user.type(screen.getByLabelText("SQL up"), up);
    await user.type(screen.getByLabelText("SQL down"), down);
    await user.click(screen.getByRole("button", { name: "Simpan draft" }));
    await waitFor(() => expect(replace).toHaveBeenCalled());
    return String(replace.mock.calls.at(-1)![0]).split("/").at(-1)!;
  }
  const bad = await save(
    "F10 failed migration for replacement",
    "ALTER TABLE public.f10_missing_replacement ADD COLUMN value int;",
    "SELECT 1;",
  );
  const failed = await approveAndExecute(await review(db, bad, "Apply"), "FAILED");
  const oldHead = await head(db);
  const replacement = await save(
    "F10 reviewed replacement",
    "ALTER TABLE public.f10_forward_items ADD COLUMN repaired boolean;",
    "ALTER TABLE public.f10_forward_items DROP COLUMN repaired;",
  );
  const applied = await approveAndExecute(await review(db, replacement, "Apply"));
  expect((await head(db)).execution_id).toBe(applied.execution_id);
  expect((await head(db)).version).toBeGreaterThan(oldHead.version + 1);
  const final = await session.call<HistoryPage>(
    "GET",
    `/databases/${db}/history?hide_rollback=true`,
  );
  expect(final.events.find((event) => event.execution_id === failed.execution_id)!.status).toBe(
    "FAILED",
  );
  expect(final.events.find((event) => event.execution_id === failure.execution_id)).toEqual(
    failure,
  );
});
