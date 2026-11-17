import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createApiClient } from "@/lib/api/client";
import type { JobSummary } from "@/lib/api/migrations";
import { DatabaseJobs } from "./database-jobs";

const api = createApiClient();
const push = vi.fn();
let params = new URLSearchParams();
vi.mock("@/components/auth-provider", () => ({ useAuth: () => ({ api }) }));
vi.mock("next/navigation", () => ({
  useSearchParams: () => params,
  usePathname: () => "/activity",
  useRouter: () => ({ push }),
}));
const job: JobSummary = {
  job_id: "job-fixture",
  request_id: "1",
  execution_id: "E1",
  database_id: "1",
  direction: "APPLY",
  mode: "BATCH",
  status: "PARTIAL",
  committed_batches: 2,
  committed_rows: 20,
  total_scope_rows: 50,
  created_at: "2026-11-17T00:00:00Z",
};
beforeEach(() => {
  params = new URLSearchParams();
  push.mockReset();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
function mount(client = new QueryClient({ defaultOptions: { queries: { retry: false } } })) {
  render(
    <QueryClientProvider client={client}>
      <DatabaseJobs id="1" />
    </QueryClientProvider>,
  );
  return client;
}

it("uses bounded server pagination, preserves opaque cursors, and resets the cursor on filter changes", async () => {
  params = new URLSearchParams({
    database: "1",
    job_status: "PARTIAL",
    job_cursor: "old+/=",
    preserved: "value",
  });
  const fetcher = vi.fn(async (path: string) => {
    expect(path).toContain("/databases/1/jobs?");
    return Response.json({ data: { jobs: [job], next_cursor: "next+/=" } });
  });
  vi.stubGlobal("fetch", fetcher);
  mount();
  expect((await screen.findByRole("link", { name: "job-fixture" })).getAttribute("href")).toBe(
    "/jobs/job-fixture",
  );
  const query = new URL("http://fixture" + fetcher.mock.calls[0][0]).searchParams;
  expect(query.get("limit")).toBe("25");
  expect(query.get("status")).toBe("PARTIAL");
  expect(query.get("cursor")).toBe("old+/=");
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Halaman berikutnya job" }));
  let next = new URL("http://fixture" + push.mock.calls.at(-1)![0]).searchParams;
  expect(next.get("job_cursor")).toBe("next+/=");
  expect(next.get("job_status")).toBe("PARTIAL");
  await user.selectOptions(screen.getByLabelText("Status job"), "FAILED");
  next = new URL("http://fixture" + push.mock.calls.at(-1)![0]).searchParams;
  expect(next.has("job_cursor")).toBe(false);
  expect(next.get("job_status")).toBe("FAILED");
  expect(next.get("database")).toBe("1");
  expect(next.get("preserved")).toBe("value");
});

it("allows returning to the first page after the server rejects a cursor", async () => {
  params.set("job_cursor", "expired");
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => Response.json({ error: { code: "INVALID_REQUEST" } }, { status: 400 })),
  );
  mount();
  await screen.findByRole("alert");
  await userEvent.click(screen.getByRole("button", { name: "Halaman pertama job" }));
  expect(
    new URL("http://fixture" + push.mock.calls.at(-1)![0]).searchParams.has("job_cursor"),
  ).toBe(false);
});

it("hides cached job data immediately after access is denied", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(["database-jobs", "1", "", ""], { jobs: [job], next_cursor: null });
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => Response.json({ error: { code: "FORBIDDEN" } }, { status: 403 })),
  );
  mount(client);
  await screen.findByText("Akses ditolak");
  await waitFor(() => expect(screen.queryByRole("link", { name: "job-fixture" })).toBeNull());
});
