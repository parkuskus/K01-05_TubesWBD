import { readFileSync } from "node:fs";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { AuthProvider, useAuth } from "@/components/auth-provider";
import { HistoryWorkspace } from "@/components/history-workspace";
import type { HistoryEvent, HistoryPage } from "@/lib/api/migrations";
import { ApiError } from "@/lib/api/client";
import { LiveSession, origin, userPassword } from "./live-session";

vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => "/history",
}));

const path = process.env.F10_ACCEPTANCE_FIXTURE;
if (!path) throw new Error("Set F10_ACCEPTANCE_FIXTURE to the fresh disposable history fixture.");
const fixture = JSON.parse(readFileSync(path, "utf8")) as {
  origin: string;
  database_id: string;
  failure_database_id: string;
  failed_job_id: string;
  review_migration_id: string;
  extra_history: number;
  history: string[];
};
if (
  fixture.origin !== origin ||
  ![fixture.database_id, fixture.failure_database_id, fixture.review_migration_id].every((id) =>
    /^[1-9]\d*$/.test(id),
  ) ||
  fixture.extra_history < 55
) {
  throw new Error(
    "History acceptance requires the explicit disposable fixture with at least 55 extra records.",
  );
}

let session: LiveSession;
let client: QueryClient;
function Ready({ children }: { children: ReactNode }) {
  return useAuth().status === "authenticated" ? children : <p>Waiting for fixture session</p>;
}
beforeEach(async () => {
  session = await new LiveSession().login("F10Viewer", userPassword);
  vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) =>
    session.forward(String(input), init),
  );
});
afterEach(() => {
  cleanup();
  client?.clear();
  vi.unstubAllGlobals();
});

it("renders real failed SQL and metadata after the target transaction rolls back", async () => {
  const history = await session.call<HistoryPage>(
    "GET",
    `/databases/${fixture.failure_database_id}/history?hide_rollback=true`,
  );
  const failure = history.events.find((event) => event.job_id === fixture.failed_job_id)!;
  expect(failure.status).toBe("FAILED");
  expect(failure.sql_capture).toBe("DISPATCHED");
  expect(failure.executed_sql).toBe("ALTER TABLE public.f10_missing_table ADD COLUMN value text;");
  expect(failure.statements[0].query).toBe(failure.executed_sql);
  expect(failure.attempt_id).toBeTruthy();
  expect(failure.migration_id).toMatch(/^\d+$/);
  expect(failure.revision_id).toMatch(/^\d+:1$/);
  expect(failure.actor_id).toBeTruthy();
  expect(history.active_head.execution_id).toBe("");
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <AuthProvider>
        <Ready>
          <HistoryWorkspace id={fixture.failure_database_id} />
        </Ready>
      </AuthProvider>
    </QueryClientProvider>,
  );
  await screen.findByText(failure.record_id);
  expect((screen.getByLabelText("Snapshot SQL attempt") as HTMLTextAreaElement).value).toBe(
    failure.executed_sql,
  );
});

it("filters successful rollback pairs before real API pagination without duplicate records", async () => {
  let allRecords: HistoryEvent[] = [];
  for (const hide of [false, true]) {
    const records: HistoryEvent[] = [];
    let cursor: string | null = "";
    do {
      const page: HistoryPage = await session.call(
        "GET",
        `/databases/${fixture.database_id}/history?hide_rollback=${hide}&limit=17${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`,
      );
      expect(page.events.length).toBeLessThanOrEqual(17);
      records.push(...page.events);
      cursor = page.next_cursor;
    } while (cursor);
    expect(new Set(records.map((record) => record.record_id)).size).toBe(records.length);
    for (const record of records) {
      expect(record.status).toBe("SUCCESS");
      expect(record.attempt_id).toBeTruthy();
      expect(record.executed_sql).toBeTruthy();
    }
    if (!hide) {
      // Count the seed exactly; the workflow suite appends its own migration.
      expect(
        records.filter((record) => record.migration_id !== fixture.review_migration_id),
      ).toHaveLength(fixture.extra_history + 5);
      allRecords = records;
    } else {
      const hiddenExecutions = new Set(
        allRecords
          .filter((record) => record.direction === "ROLLBACK" && record.reverts_execution_id)
          .flatMap((record) => [record.execution_id, record.reverts_execution_id]),
      );
      expect(records.map((record) => record.record_id)).toEqual(
        allRecords
          .filter((record) => !hiddenExecutions.has(record.execution_id))
          .map((record) => record.record_id),
      );
    }
    for (const execution of fixture.history) {
      expect(records.some((record) => record.execution_id === execution)).toBe(
        !hide || !fixture.history.slice(1, 3).includes(execution),
      );
    }
  }
});

it("denies SQL history to an authenticated user without a database grant", async () => {
  const denied = await new LiveSession().login("F10NoGrant", userPassword);
  await expect(
    denied.call("GET", `/databases/${fixture.failure_database_id}/history`),
  ).rejects.toMatchObject({ status: 403 } satisfies Partial<ApiError>);
});
