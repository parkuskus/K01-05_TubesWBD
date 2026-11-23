import { QueryClient, QueryClientProvider, focusManager } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createApiClient } from "@/lib/api/client";
import type { HistoryEvent, Job, DefinitionDTO, OperationDTO } from "@/lib/api/migrations";
import { ActivityWorkspace } from "./activity-workspace";
import { HistoryWorkspace } from "./history-workspace";
import { JobWorkspace } from "./job-workspace";
import { MigrationEditor } from "./migration-editor";
import { MigrationWorkspace } from "./migration-workspace";
import { OperationWorkspace } from "./operation-workspace";

const api = createApiClient();
const push = vi.fn();
const replace = vi.fn();
let params = new URLSearchParams();
const pathname = "/databases/1/history";
vi.mock("@/components/auth-provider", () => ({
  useAuth: () => ({ api, user: { id: "leader", is_platform_admin: false } }),
}));
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push, replace }),
  useSearchParams: () => params,
  usePathname: () => pathname,
}));

const definition: DefinitionDTO = {
  id: "m1",
  database_id: "1",
  title: "Backfill items",
  version: 1,
  revision: 1,
  checksum: "revision-checksum",
  state: "DRAFT",
  attempted_at: null,
  up_sql: "UPDATE public.items SET migrated = true;",
  down_sql: "UPDATE public.items SET migrated = false;",
  irreversible: false,
  reason: "",
  mode: "NORMAL",
  batch_plan: {},
  notes: "Check compatibility with the reporting app.",
};
const operation: OperationDTO = {
  id: "req1",
  database_id: "1",
  migration_id: "m1",
  revision: 1,
  direction: "APPLY",
  status: "PENDING_REVIEW",
  created_at: "2026-11-06T00:00:00Z",
  created_by: "leader",
  review_round: 2,
  checksum: "approved-checksum",
  expected_head: "E0",
  migration: definition,
  requirements: [
    {
      group_id: "viewers",
      group_name: "Reporting",
      grant_level: 1,
      leader_user_id: "leader",
      leader_username: "Viewer leader",
    },
    {
      group_id: "editors",
      group_name: "Core app",
      grant_level: 2,
      leader_user_id: "other",
      leader_username: "Editor leader",
    },
  ],
};
let head: {
  execution_id: string;
  migration_id: string;
  version: number;
  unresolved_reason: string;
  unresolved_execution_id?: string;
} = { execution_id: "E0", migration_id: "", version: 0, unresolved_reason: "" };
let historyTest = false;
let failedForwardOrigins: Record<string, string> = {};
const job: Job = {
  job_id: "j1",
  request_id: "req1",
  execution_id: "E1",
  database_id: "1",
  migration_id: "m1",
  revision: 1,
  expected_head: "E0",
  origin_execution_id: "E1",
  direction: "APPLY",
  mode: "BATCH",
  status: "RUNNING",
  actor_id: "editor",
  retry_count: 0,
  max_retries: 3,
  committed_batches: 2,
  committed_rows: 20000,
  total_scope_rows: 50000,
  last_committed_cursor: "20000",
  error_code: "",
  error_message: "",
  capabilities: { request_resume: false, request_compensation: false },
  created_at: "2026-11-06T00:00:00Z",
  updated_at: "2026-11-06T00:01:00Z",
  completed_at: null,
};

type Handler = (path: string, init: RequestInit) => Response | Promise<Response>;
function transport(handler: Handler, level = 2) {
  const fetcher = vi.fn((path: string, init: RequestInit) => {
    if (path.includes("/jobs?")) return Promise.resolve(data({ jobs: [], next_cursor: null }));
    if (path === "/api/v1/databases/1")
      return Promise.resolve(
        Response.json({ data: { database: { id: "1", name: "Inventory", level } } }),
      );
    if (path.includes("/history?") && !path.includes("cursor=") && !historyTest)
      return Promise.resolve(
        data({
          events: [],
          next_cursor: null,
          active_head: head,
          rollback_origins: { m1: "E1" },
          failed_forward_origins: failedForwardOrigins,
        }),
      );
    return Promise.resolve(handler(path, init));
  });
  vi.stubGlobal("fetch", fetcher);
  return fetcher;
}
function mount(content: React.ReactNode) {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, refetchOnWindowFocus: false },
      mutations: { retry: false },
    },
  });
  const view = render(<QueryClientProvider client={client}>{content}</QueryClientProvider>);
  return {
    client,
    rerender: (next = content) =>
      view.rerender(<QueryClientProvider client={client}>{next}</QueryClientProvider>),
  };
}
const data = (value: unknown, status = 200) => Response.json({ data: value }, { status });
const errorResponse = (status: number, code: string) =>
  Response.json({ error: { code, message: "Unsafe internal detail" } }, { status });

beforeEach(() => {
  vi.clearAllMocks();
  head = { execution_id: "E0", migration_id: "", version: 0, unresolved_reason: "" };
  historyTest = false;
  failedForwardOrigins = {};
  api.setCsrfToken("test-csrf");
  params = new URLSearchParams();
  focusManager.setFocused(true);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  focusManager.setFocused(undefined);
});

it("shows saved definitions and links to a new draft and the correct revision", async () => {
  transport(() => data({ migrations: [definition] }));
  mount(<MigrationWorkspace id="1" />);
  expect((await screen.findByRole("link", { name: /v1 · Backfill/ })).getAttribute("href")).toBe(
    "/databases/1/migrations/m1",
  );
  expect(screen.getByRole("link", { name: "Buat migration" }).getAttribute("href")).toBe(
    "/databases/1/migrations/new",
  );
});

it("recovers from a rejected history cursor while preserving Hide rollback", async () => {
  historyTest = true;
  params = new URLSearchParams({ hide_rollback: "true", cursor: "invalid" });
  transport(() => errorResponse(400, "INVALID_REQUEST"));
  mount(<HistoryWorkspace id="1" />);
  await screen.findByRole("alert");
  await userEvent.click(screen.getByRole("button", { name: "Halaman pertama" }));
  expect(push).toHaveBeenCalledWith("/databases/1/history?hide_rollback=true", { scroll: false });
});

it("blocks new draft creation for view-only users without loading migrations", async () => {
  const fetcher = transport(() => {
    throw new Error("Unexpected request");
  }, 1);
  mount(<MigrationEditor id="1" />);
  expect(await screen.findByText("Akses ditolak")).toBeTruthy();
  expect(fetcher).toHaveBeenCalledTimes(1);
});

it("creates an irreversible batch draft without down SQL and opens its saved URL", async () => {
  const fetcher = transport(() => data({ migration: { ...definition, id: "m2" } }, 201));
  const user = userEvent.setup();
  mount(<MigrationEditor id="1" />);
  fireEvent.change(await screen.findByLabelText("Judul migration"), {
    target: { value: "Backfill" },
  });
  fireEvent.change(screen.getByLabelText("SQL up"), { target: { value: definition.up_sql } });
  await user.click(screen.getByLabelText("Irreversible"));
  fireEvent.change(screen.getByLabelText("Alasan irreversible"), {
    target: { value: "Original values cannot be restored" },
  });
  await user.selectOptions(screen.getByLabelText("Mode eksekusi"), "BATCH");
  fireEvent.change(screen.getByLabelText("Tabel batch"), { target: { value: "items" } });
  await user.click(screen.getByRole("button", { name: "Simpan draft" }));
  await waitFor(() => expect(replace).toHaveBeenCalledWith("/databases/1/migrations/m2"));
  const [, init] = fetcher.mock.calls.find(([, init]) => init.method === "POST")!;
  expect(JSON.parse(String(init.body))).toMatchObject({
    irreversible: true,
    down_sql: "",
    reason: "Original values cannot be restored",
    mode: "BATCH",
    batch_plan: {
      table_schema: "public",
      table_name: "items",
      primary_key_column: "id",
      scope_where: "",
      batch_size: 10000,
    },
  });
  expect(init.headers).toBeInstanceOf(Headers);
  expect((init.headers as Headers).get("X-CSRF-Token")).toBe("test-csrf");
});

it("sends optimistic revision and preserves the editor after a conflict", async () => {
  const fetcher = transport((_path, init) =>
    init.method === "PATCH"
      ? errorResponse(409, "REVISION_CONFLICT")
      : data({ migration: definition }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  fireEvent.change(await screen.findByLabelText("Judul migration"), {
    target: { value: "Updated title" },
  });
  await userEvent.click(screen.getByRole("button", { name: "Simpan draft" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect((screen.getByLabelText("Judul migration") as HTMLInputElement).value).toBe(
    "Updated title",
  );
  const [, init] = fetcher.mock.calls.find(([, init]) => init.method === "PATCH")!;
  expect(JSON.parse(String(init.body)).expected_revision).toBe(1);
  expect((screen.getByRole("button", { name: "Simpan draft" }) as HTMLButtonElement).disabled).toBe(
    true,
  );
  expect(screen.getByRole("button", { name: "Muat revisi terbaru" })).toBeTruthy();
  expect(screen.queryByText("Unsafe internal detail")).toBeNull();
});

it("focuses API field errors and retains SQL for correction", async () => {
  transport((_path, init) =>
    init.method === "PATCH"
      ? Response.json(
          { error: { code: "VALIDATION_FAILED", field_errors: { up_sql: "SQL up belum valid." } } },
          { status: 422 },
        )
      : data({ migration: definition }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Simpan draft" }));
  expect(await screen.findByText("SQL up belum valid.")).toBeTruthy();
  await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText("SQL up")));
  expect((screen.getByLabelText("SQL up") as HTMLTextAreaElement).value).toBe(definition.up_sql);
});

it("preserves down SQL and batch settings when switching execution options", async () => {
  transport(() => data({ migration: definition }));
  mount(<MigrationEditor id="1" migrationId="m1" />);
  fireEvent.change(await screen.findByLabelText("SQL down"), {
    target: { value: "UPDATE items SET count = 0;" },
  });
  await userEvent.click(screen.getByLabelText("Irreversible"));
  await userEvent.click(screen.getByLabelText("Irreversible"));
  expect((screen.getByLabelText("SQL down") as HTMLTextAreaElement).value).toBe(
    "UPDATE items SET count = 0;",
  );
  await userEvent.selectOptions(screen.getByLabelText("Mode eksekusi"), "BATCH");
  fireEvent.change(screen.getByLabelText("Tabel batch"), { target: { value: "items" } });
  await userEvent.selectOptions(screen.getByLabelText("Mode eksekusi"), "NORMAL");
  await userEvent.selectOptions(screen.getByLabelText("Mode eksekusi"), "BATCH");
  expect((screen.getByLabelText("Tabel batch") as HTMLInputElement).value).toBe("items");
});

it("requires saved validation, submits the original revision for review, and invalidates validation on edit", async () => {
  const fetcher = transport((path) =>
    path.endsWith("/validate")
      ? data({
          validation: {
            revision: 1,
            checksum: definition.checksum,
            valid: true,
            errors: [],
            warnings: [
              { code: "COMPATIBILITY_UNVERIFIED", message: "Review application compatibility" },
            ],
          },
        })
      : path.endsWith("/operation-requests")
        ? data({ request: operation }, 201)
        : data({ migration: definition }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  await screen.findByLabelText("SQL up");
  expect(screen.queryByRole("button", { name: "Ajukan Apply untuk review" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Validasi revisi tersimpan" }));
  await userEvent.click(await screen.findByRole("button", { name: "Ajukan Apply untuk review" }));
  await userEvent.click(screen.getByRole("button", { name: "Ajukan review" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/operation-requests/req1"));
  const [, init] = fetcher.mock.calls.find(([path]) => path.endsWith("/operation-requests"))!;
  expect(JSON.parse(String(init.body))).toEqual({
    migration_id: "m1",
    revision: 1,
    direction: "APPLY",
    expected_head: "E0",
  });
  fireEvent.change(screen.getByLabelText("SQL up"), {
    target: { value: "UPDATE items SET migrated = false;" },
  });
  expect(screen.queryByText("Validasi lolos")).toBeNull();
  expect(
    (screen.getByRole("button", { name: "Validasi revisi tersimpan" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
});

it("keeps SQL locked after an attempt and offers rollback only for the reversible active head", async () => {
  head = { execution_id: "E1", migration_id: "m1", version: 1, unresolved_reason: "" };
  transport(() =>
    data({ migration: { ...definition, attempted_at: job.created_at, state: "LOCKED" } }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  await screen.findByText(/Perbaikan SQL harus dibuat/);
  expect(screen.queryByRole("button", { name: "Simpan draft" })).toBeNull();
  expect((screen.getByLabelText("SQL up asli") as HTMLTextAreaElement).readOnly).toBe(true);
  expect(await screen.findByRole("button", { name: "Ajukan Rollback untuk review" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Ajukan Forward untuk review" })).toBeNull();
});

it("lets a view-only leader approve only their group and round without enqueue access", async () => {
  const fetcher = transport((path) =>
    path.endsWith("/approvals")
      ? new Response(null, { status: 204 })
      : data({ request: operation }),
  );
  mount(<OperationWorkspace id="req1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Setujui untuk Reporting" }));
  expect(screen.queryByRole("button", { name: "Setujui untuk Core app" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Setujui plan" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  const [, init] = fetcher.mock.calls.find(([, init]) => init.method === "POST")!;
  expect(JSON.parse(String(init.body))).toEqual({
    group_id: "viewers",
    migration_revision: 1,
    review_round: 2,
    checksum: "approved-checksum",
  });
  expect(screen.queryByRole("button", { name: "Masukkan ke antrean" })).toBeNull();
});

it.each([403, 409])("handles approval rejection from the server (%s)", async (status) => {
  transport((path) =>
    path.endsWith("/approvals")
      ? errorResponse(status, status === 409 ? "APPROVAL_STALE" : "FORBIDDEN")
      : data({ request: operation }),
  );
  mount(<OperationWorkspace id="req1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Setujui untuk Reporting" }));
  await userEvent.click(screen.getByRole("button", { name: "Setujui plan" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(screen.queryByText("Unsafe internal detail")).toBeNull();
});

it("opens the job URL only after enqueue returns a job ID", async () => {
  const fetcher = transport((path) =>
    path.endsWith("/enqueue")
      ? data({ job: { ...job, status: "PENDING" } }, 202)
      : data({ request: { ...operation, status: "APPROVED" } }),
  );
  mount(<OperationWorkspace id="req1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Masukkan ke antrean" }));
  await userEvent.click(screen.getByRole("button", { name: "Antrekan job" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/jobs/j1"));
  const [, init] = fetcher.mock.calls.find(([path]) => path.endsWith("/enqueue"))!;
  expect((init.headers as Headers).get("Idempotency-Key")).toBe(
    "operation-req1-2-approved-checksum",
  );
});

it("checks the request after an ambiguous enqueue and never automatically publishes again", async () => {
  let queued = false;
  const fetcher = transport((path) => {
    if (path.endsWith("/enqueue")) {
      queued = true;
      throw new TypeError("Connection lost");
    }
    return data({
      request: {
        ...operation,
        status: queued ? "QUEUED" : "APPROVED",
        job_id: queued ? "j1" : undefined,
      },
    });
  });
  mount(<OperationWorkspace id="req1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Masukkan ke antrean" }));
  await userEvent.click(screen.getByRole("button", { name: "Antrekan job" }));
  await userEvent.click(await screen.findByRole("button", { name: "Periksa status pengajuan" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/jobs/j1"));
  expect(fetcher.mock.calls.filter(([, init]) => init.method === "POST")).toHaveLength(1);
});

it("refetches stale status instead of entering uncertain state when enqueue returns 409 APPROVAL_STALE", async () => {
  let stale = false;
  transport((path) => {
    if (path.endsWith("/enqueue")) {
      stale = true;
      return errorResponse(409, "APPROVAL_STALE");
    }
    return data({
      request: {
        ...operation,
        status: stale ? "STALE" : "APPROVED",
      },
    });
  });
  mount(<OperationWorkspace id="req1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Masukkan ke antrean" }));
  await userEvent.click(screen.getByRole("button", { name: "Antrekan job" }));
  expect(
    await screen.findByText(/Tinjau keadaan terbaru dan ajukan review baru dari migration/i),
  ).toBeTruthy();
  expect(screen.getByText(/Review kedaluwarsa/i)).toBeTruthy();
  expect(screen.queryByText(/Respons antrean belum terkonfirmasi/i)).toBeNull();
});

it("loads a job from its deep link, updates only committed progress, and stops polling at success", async () => {
  vi.useFakeTimers();
  let current = { ...job };
  const fetcher = transport((path) =>
    path.endsWith("/attempts") ? data({ attempts: [] }) : data({ job: current }),
  );
  mount(<JobWorkspace id="j1" />);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(10);
  });
  expect(screen.getByRole("progressbar").getAttribute("aria-valuenow")).toBe("40");
  current = { ...job, status: "SUCCESS", committed_rows: 50000, committed_batches: 5 };
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2100);
  });
  expect(screen.getByText("Berhasil")).toBeTruthy();
  expect(screen.getByRole("progressbar").getAttribute("aria-valuenow")).toBe("100");
  const calls = fetcher.mock.calls.length;
  await act(async () => {
    await vi.advanceTimersByTimeAsync(10000);
  });
  expect(fetcher.mock.calls.length).toBe(calls);
});

it("stops interval fetching while the page is hidden and resumes when focused", async () => {
  vi.useFakeTimers();
  const fetcher = transport((path) =>
    path.endsWith("/attempts") ? data({ attempts: [] }) : data({ job }),
  );
  mount(<JobWorkspace id="j1" />);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(10);
  });
  focusManager.setFocused(false);
  const count = fetcher.mock.calls.length;
  await act(async () => {
    await vi.advanceTimersByTimeAsync(5000);
  });
  expect(fetcher.mock.calls.length).toBe(count);
  await act(async () => {
    focusManager.setFocused(true);
    await vi.advanceTimersByTimeAsync(2100);
  });
  expect(fetcher.mock.calls.length).toBeGreaterThan(count);
});

it.each(["PARTIAL", "PARTIALLY_REVERTED"] as const)(
  "submits recovery through a new review for %s without sending replacement SQL",
  async (status) => {
    const fetcher = transport((path) =>
      path.endsWith("/operation-requests")
        ? data({ request: operation }, 201)
        : path.endsWith("/attempts")
          ? data({ attempts: [] })
          : data({
              job: {
                ...job,
                status,
                capabilities: { request_resume: true, request_compensation: true },
              },
            }),
    );
    mount(<JobWorkspace id="j1" />);
    const label = status === "PARTIAL" ? "Ajukan kompensasi" : "Ajukan lanjutkan kompensasi";
    await userEvent.click(await screen.findByRole("button", { name: label }));
    await userEvent.click(screen.getByRole("button", { name: "Ajukan review pemulihan" }));
    await waitFor(() => expect(push).toHaveBeenCalledWith("/operation-requests/req1"));
    const [, init] = fetcher.mock.calls.find(([, init]) => init.method === "POST")!;
    expect(JSON.parse(String(init.body))).toEqual({
      migration_id: "m1",
      revision: 1,
      expected_head: "E0",
      direction: "COMPENSATE",
      origin_execution_id: "E1",
    });
    if (status === "PARTIALLY_REVERTED")
      expect(screen.queryByRole("button", { name: "Ajukan lanjutkan" })).toBeNull();
  },
);

it("keeps UNKNOWN gated even if recovery capabilities are incorrectly offered", async () => {
  transport((path) =>
    path.endsWith("/attempts")
      ? data({ attempts: [] })
      : data({
          job: {
            ...job,
            status: "UNKNOWN",
            capabilities: { request_resume: true, request_compensation: true },
          },
        }),
  );
  mount(<JobWorkspace id="j1" />);
  expect(await screen.findByText(/Hasil commit belum dapat dipastikan/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Ajukan lanjutkan" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Ajukan kompensasi" })).toBeNull();
});

it("shows failed attempts and the exact SQL separately from committed history", async () => {
  transport((path) =>
    path.endsWith("/attempts")
      ? data({
          attempts: [
            {
              attempt_id: "a1",
              job_id: "j1",
              execution_id: "E1",
              attempt_no: 1,
              status: "ROLLED_BACK",
              executed_sql: definition.up_sql,
              error_code: "23505",
              error_message: "Constraint violation",
              started_at: job.created_at,
              finished_at: job.updated_at,
            },
          ],
        })
      : data({ job: { ...job, status: "FAILED" } }),
  );
  mount(<JobWorkspace id="j1" />);
  await userEvent.click(await screen.findByText(/Attempt 1 ·/));
  expect((screen.getByLabelText("SQL attempt") as HTMLTextAreaElement).value).toBe(
    definition.up_sql,
  );
  expect(screen.getByText(/23505 · Constraint violation/)).toBeTruthy();
});

it("uses server-filtered E1–E5 history before pagination and resets the cursor when Hide rollback changes", async () => {
  historyTest = true;
  params = new URLSearchParams({ cursor: "old-cursor" });
  const events: HistoryEvent[] = ["E1", "E2", "E3", "E4", "E5"].map((execution_id, index) => ({
    record_id: `commit:${index}`,
    record_kind: "COMMIT",
    event_time: job.created_at,
    status: "SUCCESS",
    sql_capture: "COMMIT_PROOF",
    statements: [],
    request_id: `request-${index}`,
    plan_checksum: "snapshot-checksum",
    execution_id,
    job_id: `j${index}`,
    migration_id: index === 0 ? "A" : index === 4 ? "C" : "B",
    revision_id: "r1",
    version: index === 0 ? "1" : index === 4 ? "3" : "2",
    direction: index === 2 ? "ROLLBACK" : index === 3 ? "FORWARD" : "APPLY",
    mode: "NORMAL",
    executed_sql: definition.up_sql,
    actor_id: "editor",
    reverts_execution_id: index === 2 ? "E2" : "",
    committed_at: job.created_at,
  }));
  const fetcher = transport((path) =>
    data({
      events: path.includes("hide_rollback=true")
        ? events.filter((event) => !["E2", "E3"].includes(event.execution_id))
        : events,
      next_cursor: "next",
    }),
  );
  const { rerender } = mount(<HistoryWorkspace id="1" />);
  await screen.findByText(/v2 · Rollback · E3/);
  expect(screen.getAllByLabelText("SQL pada catatan commit")).toHaveLength(5);
  await userEvent.click(screen.getByLabelText("Hide rollback"));
  expect(push).toHaveBeenCalledWith("/databases/1/history?hide_rollback=true", { scroll: false });
  params = new URLSearchParams({ hide_rollback: "true" });
  rerender(<HistoryWorkspace id="1" />);
  await waitFor(() => expect(screen.queryByText(/v2 · Rollback · E3/)).toBeNull());
  expect(await screen.findByText(/v2 · Forward · E4/)).toBeTruthy();
  expect(screen.getByText(/v1 · Apply · E1/)).toBeTruthy();
  expect(screen.getByText(/v3 · Apply · E5/)).toBeTruthy();
  expect(
    fetcher.mock.calls.some(([path]) => path === "/api/v1/databases/1/history?hide_rollback=true"),
  ).toBe(true);
  await userEvent.click(screen.getByRole("button", { name: "Halaman berikutnya" }));
  expect(push).toHaveBeenCalledWith("/databases/1/history?hide_rollback=true&cursor=next", {
    scroll: false,
  });
});

it.each([403, 404, 503])(
  "shows a real job API error without fabricated progress (%s)",
  async (status) => {
    const fetcher = transport(() => errorResponse(status, "UNAVAILABLE"));
    mount(<JobWorkspace id="j1" />);
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();
    expect(fetcher.mock.calls.some(([path]) => path.endsWith("/attempts"))).toBe(false);
  },
);

it("loads the review inbox for the selected accessible database and links to its job", async () => {
  params = new URLSearchParams({ database: "1" });
  const fetcher = transport((path) =>
    path === "/api/v1/databases"
      ? data({ databases: [{ id: "1", name: "Inventory", level: 1 }] })
      : data({ requests: [{ ...operation, status: "QUEUED", job_id: "j1" }] }),
  );
  mount(<ActivityWorkspace />);
  expect((await screen.findByRole("link", { name: "Pantau job" })).getAttribute("href")).toBe(
    "/jobs/j1",
  );
  expect(screen.getByRole("link", { name: definition.title }).getAttribute("href")).toBe(
    "/operation-requests/req1",
  );
  expect(fetcher.mock.calls.some(([path]) => path.endsWith("/jobs"))).toBe(false);
});

it("hides previously loaded job details when access is revoked", async () => {
  let revoked = false;
  transport((path) =>
    revoked
      ? errorResponse(403, "FORBIDDEN")
      : path.endsWith("/attempts")
        ? data({ attempts: [] })
        : data({ job }),
  );
  mount(<JobWorkspace id="j1" />);
  await screen.findByRole("progressbar");
  revoked = true;
  await userEvent.click(screen.getByRole("button", { name: "Perbarui status" }));
  expect(await screen.findByText("Akses ditolak")).toBeTruthy();
  expect(screen.queryByRole("progressbar")).toBeNull();
  expect(screen.queryByText("E1")).toBeNull();
});

it("keeps the same enqueue key after checking an unsuccessful ambiguous submission", async () => {
  let submissions = 0;
  const fetcher = transport((path) => {
    if (path.endsWith("/enqueue")) {
      submissions++;
      if (submissions === 1) throw new TypeError("Connection lost");
      return data({ job: { ...job, status: "PENDING" } }, 202);
    }
    return data({ request: { ...operation, status: "APPROVED" } });
  });
  mount(<OperationWorkspace id="req1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Masukkan ke antrean" }));
  await userEvent.click(screen.getByRole("button", { name: "Antrekan job" }));
  await userEvent.click(await screen.findByRole("button", { name: "Periksa status pengajuan" }));
  await userEvent.click(await screen.findByRole("button", { name: "Masukkan ke antrean" }));
  await userEvent.click(screen.getByRole("button", { name: "Antrekan job" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/jobs/j1"));
  const keys = fetcher.mock.calls
    .filter(([, init]) => init.method === "POST")
    .map(([, init]) => (init.headers as Headers).get("Idempotency-Key"));
  expect(keys).toEqual([
    "operation-req1-2-approved-checksum",
    "operation-req1-2-approved-checksum",
  ]);
});

it("requests a resume of the same execution and handles a forbidden recovery", async () => {
  const fetcher = transport((path) =>
    path.endsWith("/operation-requests")
      ? errorResponse(403, "FORBIDDEN")
      : path.endsWith("/attempts")
        ? data({ attempts: [] })
        : data({
            job: {
              ...job,
              status: "PARTIAL",
              capabilities: { request_resume: true, request_compensation: false },
            },
          }),
  );
  mount(<JobWorkspace id="j1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Ajukan lanjutkan" }));
  await userEvent.click(screen.getByRole("button", { name: "Ajukan review pemulihan" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  const [, init] = fetcher.mock.calls.find(([, init]) => init.method === "POST")!;
  expect(JSON.parse(String(init.body))).toEqual({
    migration_id: "m1",
    revision: 1,
    expected_head: "E0",
    direction: "RESUME",
    origin_execution_id: "E1",
  });
  expect(screen.getByRole("dialog")).toBeTruthy();
});

it("explains unsafe compensation and prevents another recovery submission", async () => {
  transport((path) =>
    path.endsWith("/attempts")
      ? data({ attempts: [] })
      : data({
          job: {
            ...job,
            status: "PARTIALLY_REVERTED",
            error_code: "UNSAFE_BATCH_COMPENSATION",
            capabilities: { request_resume: true, request_compensation: true },
          },
        }),
  );
  mount(<JobWorkspace id="j1" />);
  expect(await screen.findByText(/Buat migration perbaikan baru/)).toBeTruthy();
  expect(screen.getByRole("link", { name: "Buat migration perbaikan" }).getAttribute("href")).toBe(
    "/databases/1/migrations/new",
  );
  expect(
    (screen.getByRole("button", { name: "Ajukan lanjutkan kompensasi" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
});

it("explains corrective execution binding and submits the unresolved origin without replacement recovery SQL", async () => {
  head = {
    execution_id: "E0",
    migration_id: "previous",
    version: 0,
    unresolved_reason: "PARTIAL",
    unresolved_execution_id: "partial-origin",
  };
  const fetcher = transport((path) =>
    path.endsWith("/validate")
      ? data({
          validation: {
            revision: 1,
            checksum: definition.checksum,
            valid: true,
            errors: [],
            warnings: [],
          },
        })
      : path.endsWith("/operation-requests")
        ? data({ request: operation }, 201)
        : data({ migration: definition }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  const warning = await screen.findByRole("complementary", { name: "Migration perbaikan" });
  expect(warning.textContent).toContain("partial-origin");
  expect(warning.textContent).toContain("kondisi data yang tersisa");
  await userEvent.click(screen.getByRole("button", { name: "Validasi revisi tersimpan" }));
  await userEvent.click(await screen.findByRole("button", { name: "Ajukan Apply untuk review" }));
  expect(screen.getByRole("dialog").textContent).toContain("terikat execution partial-origin");
  await userEvent.click(screen.getByRole("button", { name: "Ajukan review" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/operation-requests/req1"));
  const [, init] = fetcher.mock.calls.find(([path]) => path.endsWith("/operation-requests"))!;
  expect(JSON.parse(String(init.body))).toEqual({
    migration_id: "m1",
    revision: 1,
    direction: "APPLY",
    expected_head: "E0",
    origin_execution_id: "partial-origin",
  });
});

it.each(["ROLLBACK", "FORWARD"] as const)(
  "submits %s with the saved revision and head, without replacement SQL",
  async (direction) => {
    head =
      direction === "ROLLBACK"
        ? { execution_id: "E1", migration_id: "m1", version: 1, unresolved_reason: "" }
        : { execution_id: "E0", migration_id: "", version: 0, unresolved_reason: "" };
    const fetcher = transport((path) =>
      path.endsWith("/operation-requests")
        ? data({ request: operation }, 201)
        : data({ migration: { ...definition, attempted_at: job.created_at, state: "LOCKED" } }),
    );
    mount(<MigrationEditor id="1" migrationId="m1" />);
    await userEvent.click(
      await screen.findByRole("button", {
        name: `Ajukan ${direction === "ROLLBACK" ? "Rollback" : "Forward"} untuk review`,
      }),
    );
    await userEvent.click(screen.getByRole("button", { name: "Ajukan review" }));
    await waitFor(() => expect(push).toHaveBeenCalledWith("/operation-requests/req1"));
    const [, init] = fetcher.mock.calls.find(([path]) => path.endsWith("/operation-requests"))!;
    expect(JSON.parse(String(init.body))).toEqual({
      migration_id: "m1",
      revision: 1,
      direction,
      expected_head: head.execution_id,
      ...(direction === "FORWARD" ? { origin_execution_id: "E1" } : {}),
    });
  },
);

it("loads a fresh schema diff into the new editor and requires recovery SQL before saving", async () => {
  params = new URLSearchParams({ reference_schema: "reference", target_schema: "public" });
  const fetcher = transport((path) =>
    path.includes("/schema-diff?")
      ? data({ diff: { sql: "ALTER TABLE public.items ADD COLUMN label text;" } })
      : data({ migration: definition }),
  );
  mount(<MigrationEditor id="1" />);
  expect(((await screen.findByLabelText("SQL up")) as HTMLTextAreaElement).value).toBe(
    "ALTER TABLE public.items ADD COLUMN label text;",
  );
  expect((screen.getByLabelText("Judul migration") as HTMLInputElement).value).toBe(
    "Sync public with reference",
  );
  expect((screen.getByLabelText("SQL down") as HTMLTextAreaElement).required).toBe(true);
  expect(fetcher.mock.calls.some(([, init]) => init.method === "POST")).toBe(false);
});

it("keeps an existing definition read-only for view-only users and never loads execution state", async () => {
  const fetcher = transport(() => data({ migration: definition }), 1);
  mount(<MigrationEditor id="1" migrationId="m1" />);
  expect(((await screen.findByLabelText("SQL up asli")) as HTMLTextAreaElement).readOnly).toBe(
    true,
  );
  expect(screen.queryByRole("button", { name: "Simpan draft" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Validasi revisi tersimpan" })).toBeNull();
  expect(fetcher.mock.calls.some(([path]) => path.includes("/history"))).toBe(false);
});

it("rejects validation for a different checksum even when the revision number matches", async () => {
  transport((path) =>
    path.endsWith("/validate")
      ? data({
          validation: { revision: 1, checksum: "changed", valid: true, errors: [], warnings: [] },
        })
      : data({ migration: definition }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Validasi revisi tersimpan" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Ajukan Apply untuk review" })).toBeNull();
});

it("preserves the original scope when requesting recovery from a later recovery job", async () => {
  const fetcher = transport((path) =>
    path.endsWith("/operation-requests")
      ? data({ request: operation }, 201)
      : path.endsWith("/attempts")
        ? data({ attempts: [] })
        : data({
            job: {
              ...job,
              direction: "RESUME",
              execution_id: "recovery-execution",
              origin_execution_id: "E1",
              status: "PARTIAL",
              capabilities: { request_resume: true, request_compensation: true },
            },
          }),
  );
  mount(<JobWorkspace id="j1" />);
  await userEvent.click(await screen.findByRole("button", { name: "Ajukan lanjutkan" }));
  await userEvent.click(screen.getByRole("button", { name: "Ajukan review pemulihan" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/operation-requests/req1"));
  const [, init] = fetcher.mock.calls.find(([, init]) => init.method === "POST")!;
  expect(JSON.parse(String(init.body)).origin_execution_id).toBe("E1");
});

it("keeps failed attempts with the same execution ID visible after successful retry and rollback", async () => {
  historyTest = true;
  const base: HistoryEvent = {
    record_id: "attempt:failed",
    record_kind: "ATTEMPT",
    event_time: job.created_at,
    attempt_id: "failed",
    attempt_no: 1,
    status: "FAILED",
    attempt_status: "ROLLED_BACK",
    sql_capture: "DISPATCHED",
    statements: [],
    request_id: "review-1",
    plan_checksum: "frozen",
    execution_id: "E2",
    job_id: "j1",
    migration_id: "B",
    revision_id: "B:1",
    version: "2",
    direction: "APPLY",
    mode: "NORMAL",
    executed_sql: "SELECT 'failed SQL snapshot';",
    actor_id: "original-actor",
    reverts_execution_id: "",
    started_at: job.created_at,
    finished_at: job.created_at,
    error_code: "40001",
  };
  const failedDown: HistoryEvent = {
    ...base,
    record_id: "attempt:down-failed",
    attempt_id: "down-failed",
    execution_id: "E3",
    direction: "ROLLBACK",
    executed_sql: "SELECT 'failed down snapshot';",
  };
  const events: HistoryEvent[] = [
    base,
    {
      ...base,
      record_id: "attempt:success",
      attempt_id: "success",
      attempt_no: 2,
      status: "SUCCESS",
      error_code: "",
    },
    failedDown,
    {
      ...failedDown,
      record_id: "attempt:down-success",
      attempt_id: "down-success",
      status: "SUCCESS",
      reverts_execution_id: "E2",
      error_code: "",
    },
  ];
  transport((path) =>
    data({
      events: path.includes("hide_rollback=true") ? [base, failedDown] : events,
      next_cursor: null,
    }),
  );
  const { rerender } = mount(<HistoryWorkspace id="1" />);
  await screen.findByText("attempt:success");
  expect(screen.getAllByLabelText("Snapshot SQL attempt")).toHaveLength(4);
  await userEvent.click(screen.getByLabelText("Hide rollback"));
  params = new URLSearchParams({ hide_rollback: "true" });
  rerender(<HistoryWorkspace id="1" />);
  await waitFor(() => expect(screen.queryByText("attempt:success")).toBeNull());
  expect(await screen.findByText("attempt:failed")).toBeTruthy();
  expect(screen.getByText("attempt:down-failed")).toBeTruthy();
  expect(
    screen
      .getAllByLabelText("Snapshot SQL attempt")
      .map((field) => (field as HTMLTextAreaElement).value),
  ).toEqual([base.executed_sql, failedDown.executed_sql]);
});

it("offers failed Forward with the original revision and a separate replacement link", async () => {
  head = { execution_id: "E0", migration_id: "", version: 0, unresolved_reason: "" };
  failedForwardOrigins = { m1: "failed-execution" };
  const fetcher = transport((path) =>
    path.endsWith("/operation-requests")
      ? data({ request: operation }, 201)
      : data({ migration: { ...definition, attempted_at: job.created_at, state: "LOCKED" } }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  const replacement = await screen.findByRole("link", { name: "buat migration pengganti" });
  expect(replacement.getAttribute("href")).toBe("/databases/1/migrations/new");
  expect((screen.getByLabelText("SQL up asli") as HTMLTextAreaElement).readOnly).toBe(true);
  await userEvent.click(await screen.findByRole("button", { name: "Ajukan Forward untuk review" }));
  await userEvent.click(screen.getByRole("button", { name: "Ajukan review" }));
  await waitFor(() => expect(push).toHaveBeenCalledWith("/operation-requests/req1"));
  const [, init] = fetcher.mock.calls.find(([path]) => path.endsWith("/operation-requests"))!;
  expect(JSON.parse(String(init.body))).toEqual({
    migration_id: "m1",
    revision: 1,
    direction: "FORWARD",
    expected_head: "E0",
    origin_execution_id: "failed-execution",
  });
});

it("guides users to edit an existing draft instead of creating a duplicate draft and uses green primary buttons for Forward and Rollback", async () => {
  transport(() => data({ migrations: [definition] }));
  mount(<MigrationWorkspace id="1" />);
  expect((await screen.findByRole("link", { name: "Edit draft v1" })).getAttribute("href")).toBe(
    "/databases/1/migrations/m1",
  );
  cleanup();

  transport(() => data({ migrations: [definition] }));
  mount(<MigrationEditor id="1" />);
  expect((await screen.findByRole("link", { name: "Edit draft v1" })).getAttribute("href")).toBe(
    "/databases/1/migrations/m1",
  );
  expect(screen.queryByRole("button", { name: "Simpan draft" })).toBeNull();
  cleanup();

  head = { execution_id: "E1", migration_id: "m1", version: 1, unresolved_reason: "" };
  transport(() =>
    data({ migration: { ...definition, attempted_at: job.created_at, state: "LOCKED" } }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  const rollbackBtn = await screen.findByRole("button", { name: "Ajukan Rollback untuk review" });
  expect(rollbackBtn.className).toContain("bg-accent");
  cleanup();

  head = { execution_id: "E0", migration_id: "", version: 0, unresolved_reason: "" };
  failedForwardOrigins = { m1: "failed-execution" };
  transport(() =>
    data({ migration: { ...definition, attempted_at: job.created_at, state: "LOCKED" } }),
  );
  mount(<MigrationEditor id="1" migrationId="m1" />);
  const forwardBtn = await screen.findByRole("button", { name: "Ajukan Forward untuk review" });
  expect(forwardBtn.className).toContain("bg-accent");
});
