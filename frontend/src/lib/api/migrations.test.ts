import { afterEach, expect, it, vi } from "vitest";
import { createApiClient } from "./client";
import { migrationApi, type OperationDTO } from "./migrations";

afterEach(() => vi.unstubAllGlobals());

const operation: OperationDTO = {
  id: "old-request",
  database_id: "1",
  migration_id: "2",
  revision: 1,
  direction: "APPLY",
  expected_head: "E1",
  checksum: "checksum",
  status: "QUEUED",
  review_round: 1,
  created_by: "3",
  created_at: "2026-11-11T00:00:00Z",
  job_id: "old-job",
  migration: {
    id: "2",
    database_id: "1",
    version: 2,
    revision: 1,
    state: "LOCKED",
    mode: "NORMAL",
    title: "Backfill",
    checksum: "revision-checksum",
    attempted_at: "2026-11-11T00:00:00Z",
    up_sql: "SELECT 1",
    down_sql: "SELECT 2",
    irreversible: false,
    reason: "",
    batch_plan: {},
    notes: "Compatibility reviewed",
  },
  requirements: [],
};

it("links an older queued request directly without listing database jobs", async () => {
  const fetcher = vi.fn<typeof fetch>(async () => Response.json({ data: { request: operation } }));
  vi.stubGlobal("fetch", fetcher);
  const request = await migrationApi(createApiClient()).operation("old-request");
  expect(request.job_id).toBe("old-job");
  expect(fetcher).toHaveBeenCalledTimes(1);
  expect(fetcher.mock.calls[0][0]).toBe("/api/v1/operation-requests/old-request");
});

it("uses job links on inbox requests and preserves requests without jobs", async () => {
  const fetcher = vi.fn<typeof fetch>(async () =>
    Response.json({
      data: { requests: [operation, { ...operation, id: "draft", job_id: undefined }] },
    }),
  );
  vi.stubGlobal("fetch", fetcher);
  const inbox = await migrationApi(createApiClient()).operations("1");
  expect(inbox.requests.map((request) => request.job_id)).toEqual(["old-job", null]);
  expect(fetcher).toHaveBeenCalledTimes(1);
});

it("passes an opaque history cursor unchanged through URL encoding", async () => {
  const cursor = "opaque+/=?";
  const fetcher = vi.fn<typeof fetch>(async () =>
    Response.json({ data: { events: [], next_cursor: null } }),
  );
  vi.stubGlobal("fetch", fetcher);
  await migrationApi(createApiClient()).history("1", true, cursor);
  const path = String(fetcher.mock.calls[0][0]);
  const query = new URL(path, "http://localhost").searchParams;
  expect(query.get("cursor")).toBe(cursor);
  expect(query.get("hide_rollback")).toBe("true");
});
