import { json, mutationResource, resource, resourceID, type ApiClient } from "./resources";
import type { JobStatus } from "./types";

export type Direction = "APPLY" | "ROLLBACK" | "FORWARD" | "RESUME" | "COMPENSATE";
export type ExecutionMode = "NORMAL" | "BATCH";
export type BatchConfig = {
  table_schema: string;
  table_name: string;
  primary_key_column: string;
  scope_where: string;
  batch_size: number;
};
export type DraftInput = {
  title: string;
  up_sql: string;
  down_sql: string;
  is_irreversible: boolean;
  irreversible_reason: string;
  mode: ExecutionMode;
  batch: BatchConfig | null;
  compatibility_notes: string;
};
export type MigrationDefinition = DraftInput & {
  id: string;
  database_id: string;
  version: string;
  revision_id: string;
  revision: number;
  checksum: string;
  state: "DRAFT" | "IN_REVIEW" | "LOCKED";
  ever_executed: boolean;
};
export type ValidationReport = {
  revision_id: string;
  checksum: string;
  valid: boolean;
  checks: { code: string; valid: boolean; message: string }[];
  warnings: string[];
};
export type OperationStatus =
  "PENDING_REVIEW" | "APPROVED" | "QUEUED" | "REJECTED" | "STALE" | "CANCELLED";
export type OperationSummary = {
  id: string;
  database_id: string;
  migration_id: string;
  title: string;
  direction: Direction;
  status: OperationStatus;
  created_at: string;
  job_id: string | null;
};
export type OperationRequest = OperationSummary & {
  created_by: string;
  revision: number;
  round: number;
  plan_checksum: string;
  compatibility_notes: string;
  plan: DraftInput & {
    revision_id: string;
    version: string;
    expected_active_head: string;
    origin_execution_id: string;
  };
  requirements: {
    group_id: string;
    group_name: string;
    access_level: 1 | 2;
    leader_id: string | null;
    leader_name: string | null;
    status: "PENDING" | "APPROVED" | "REJECTED" | "STALE";
  }[];
};
export type OperationInput = {
  migration_id: string;
  revision: number;
  direction: Direction;
  expected_head: string;
  origin_execution_id?: string;
};
export type Job = {
  job_id: string;
  request_id: string;
  execution_id: string;
  database_id: string;
  migration_id: string;
  revision: number;
  expected_head: string;
  origin_execution_id: string;
  direction: Direction;
  mode: ExecutionMode;
  status: JobStatus;
  actor_id: string;
  retry_count: number;
  max_retries: number;
  committed_batches: number;
  committed_rows: number;
  total_scope_rows: number;
  last_committed_cursor: string;
  error_code: string;
  error_message: string;
  capabilities: { request_resume: boolean; request_compensation: boolean };
  created_at: string;
  updated_at: string;
  completed_at?: string | null;
};
export type JobAttempt = {
  attempt_id: string;
  job_id: string;
  execution_id: string;
  attempt_no: number;
  status: "STARTED" | "COMMITTED" | "ROLLED_BACK" | "FAILED" | "UNKNOWN";
  executed_sql: string;
  error_code: string;
  error_message: string;
  started_at: string;
  finished_at: string | null;
};
export type JobSummary = Pick<
  Job,
  | "job_id"
  | "request_id"
  | "execution_id"
  | "database_id"
  | "direction"
  | "mode"
  | "status"
  | "committed_batches"
  | "committed_rows"
  | "total_scope_rows"
  | "created_at"
>;
export type JobsPage = { jobs: JobSummary[]; next_cursor: string | null };
export type HistoryEvent = {
  record_id: string;
  record_kind: "ATTEMPT" | "COMMIT";
  event_time: string;
  attempt_id?: string;
  attempt_no?: number;
  status: JobStatus;
  attempt_status?: string;
  sql_capture: "DISPATCHED" | "NOT_EXECUTED" | "UNKNOWN" | "LEGACY_UNVERIFIED" | "COMMIT_PROOF";
  statements: { query: string; parameters: unknown[]; dispatched_at: string }[];
  legacy_sql?: string;
  error_code?: string;
  started_at?: string;
  finished_at?: string;
  request_id: string;
  plan_checksum: string;
  execution_id: string;
  job_id: string;
  migration_id: string;
  revision_id: string;
  version: string;
  direction: Direction;
  mode: ExecutionMode;
  executed_sql: string;
  actor_id: string;
  reverts_execution_id: string;
  committed_at?: string;
};

export type HistoryPage = {
  events: HistoryEvent[];
  next_cursor: string | null;
  active_head: {
    execution_id: string;
    migration_id: string;
    version: number;
    unresolved_execution_id?: string;
    unresolved_reason: string;
  };
  rollback_origins: Record<string, string>;
  failed_forward_origins?: Record<string, string>;
};

export type DefinitionDTO = {
  id: string;
  database_id: string;
  version: number;
  revision: number;
  checksum: string;
  state: MigrationDefinition["state"];
  attempted_at: string | null;
  title: string;
  up_sql: string;
  down_sql: string;
  irreversible: boolean;
  reason: string;
  mode: ExecutionMode;
  batch_plan: BatchConfig | Record<string, never>;
  notes: string;
};
export type OperationDTO = {
  id: string;
  job_id?: string;
  database_id: string;
  migration_id: string;
  revision: number;
  direction: Direction;
  expected_head: string;
  origin_execution_id?: string;
  checksum: string;
  status: OperationStatus;
  review_round: number;
  created_by: string;
  created_at: string;
  migration: DefinitionDTO;
  requirements: {
    group_id: string;
    group_name: string;
    leader_user_id: string;
    leader_username: string;
    grant_level: 1 | 2;
    vote?: { actor_id: string; decision: string; created_at: string };
  }[];
};

function definition(item: DefinitionDTO): MigrationDefinition {
  return {
    id: item.id,
    database_id: item.database_id,
    version: String(item.version),
    revision: item.revision,
    revision_id: `${item.id}:${item.revision}`,
    checksum: item.checksum,
    state: item.state,
    ever_executed: item.attempted_at !== null || item.state === "LOCKED",
    title: item.title,
    up_sql: item.up_sql,
    down_sql: item.down_sql,
    is_irreversible: item.irreversible,
    irreversible_reason: item.reason,
    mode: item.mode,
    batch: item.mode === "BATCH" ? (item.batch_plan as BatchConfig) : null,
    compatibility_notes: item.notes,
  };
}

function draft(input: DraftInput) {
  return {
    title: input.title,
    up_sql: input.up_sql,
    down_sql: input.down_sql,
    irreversible: input.is_irreversible,
    reason: input.irreversible_reason,
    mode: input.mode,
    batch_plan: input.batch ?? {},
    notes: input.compatibility_notes,
  };
}

function review(item: OperationDTO): OperationRequest {
  const migration = definition(item.migration);
  return {
    id: item.id,
    database_id: item.database_id,
    migration_id: item.migration_id,
    revision: item.revision,
    created_by: item.created_by,
    title: migration.title,
    direction: item.direction,
    status: item.status,
    created_at: item.created_at,
    job_id: item.job_id || null,
    round: item.review_round,
    plan_checksum: item.checksum,
    compatibility_notes: migration.compatibility_notes,
    plan: {
      ...migration,
      expected_active_head: item.expected_head,
      origin_execution_id: item.origin_execution_id ?? "",
    },
    requirements: item.requirements.map((group) => ({
      group_id: group.group_id,
      group_name: group.group_name,
      access_level: group.grant_level,
      leader_id: group.leader_user_id,
      leader_name: group.leader_username,
      status:
        item.status === "STALE"
          ? "STALE"
          : group.vote?.decision === "APPROVE"
            ? "APPROVED"
            : "PENDING",
    })),
  };
}

export function migrationApi(api: ApiClient) {
  const database = (id: string) => `/databases/${resourceID(id)}`;
  const definitionPath = (id: string, migration: string) =>
    `${database(id)}/migrations/${resourceID(migration)}`;
  const operation = (id: string) => `/operation-requests/${resourceID(id)}`;
  return {
    list: async (id: string, signal?: AbortSignal) => {
      const data = await resource<{ migrations: DefinitionDTO[] }>(
        api,
        `${database(id)}/migrations`,
        signal,
      );
      return { migrations: data.migrations.map(definition) };
    },
    get: async (id: string, migration: string, signal?: AbortSignal) =>
      definition(
        (await resource<{ migration: DefinitionDTO }>(api, definitionPath(id, migration), signal))
          .migration,
      ),
    create: async (id: string, input: DraftInput) =>
      definition(
        (
          await mutationResource<{ migration: DefinitionDTO }>(
            api,
            `${database(id)}/migrations`,
            json("POST", draft(input)),
          )
        ).migration,
      ),
    update: async (id: string, migration: string, expected_revision: number, input: DraftInput) =>
      definition(
        (
          await mutationResource<{ migration: DefinitionDTO }>(
            api,
            definitionPath(id, migration),
            json("PATCH", { ...draft(input), expected_revision }),
          )
        ).migration,
      ),
    validate: async (id: string, migration: string) => {
      const { validation } = await mutationResource<{
        validation: {
          revision: number;
          checksum: string;
          valid: boolean;
          errors: { code: string; message: string }[];
          warnings: { code: string; message: string }[];
        };
      }>(api, `${definitionPath(id, migration)}/validate`, json("POST", {}));
      return {
        revision_id: `${migration}:${validation.revision}`,
        checksum: validation.checksum,
        valid: validation.valid,
        checks: validation.errors.map((error) => ({ ...error, valid: false })),
        warnings: validation.warnings.map((warning) => warning.message),
      };
    },
    operations: async (id: string, signal?: AbortSignal) => {
      const data = await resource<{ requests: OperationDTO[] }>(
        api,
        `${database(id)}/operation-requests`,
        signal,
      );
      return { requests: data.requests.map(review) };
    },
    operation: async (id: string, signal?: AbortSignal) => {
      const { request } = await resource<{ request: OperationDTO }>(api, operation(id), signal);
      return review(request);
    },
    requestOperation: async (id: string, input: OperationInput) => {
      const { request } = await mutationResource<{ request: OperationDTO }>(
        api,
        `${database(id)}/operation-requests`,
        json("POST", input),
      );
      return review(request);
    },
    approve: (request: OperationRequest, group_id: string) =>
      api.request(
        `${operation(request.id)}/approvals`,
        json("POST", {
          group_id,
          review_round: request.round,
          migration_revision: request.revision,
          checksum: request.plan_checksum,
        }),
      ),
    enqueue: async (request: OperationRequest) =>
      (
        await mutationResource<{ job: Pick<Job, "job_id" | "execution_id" | "status"> }>(
          api,
          `${operation(request.id)}/enqueue`,
          {
            ...json("POST", {}),
            headers: {
              "Idempotency-Key": `operation-${request.id}-${request.round}-${request.plan_checksum}`,
            },
          },
        )
      ).job,
    job: async (id: string, signal?: AbortSignal) =>
      (await resource<{ job: Job }>(api, `/jobs/${resourceID(id)}`, signal)).job,
    jobs: (id: string, status: string, cursor: string, signal?: AbortSignal) =>
      resource<JobsPage>(
        api,
        `${database(id)}/jobs?${new URLSearchParams({ limit: "25", ...(status ? { status } : {}), ...(cursor ? { cursor } : {}) })}`,
        signal,
      ),
    attempts: (id: string, signal?: AbortSignal) =>
      resource<{ attempts: JobAttempt[] }>(api, `/jobs/${resourceID(id)}/attempts`, signal),
    history: (id: string, hide: boolean, cursor: string, signal?: AbortSignal) =>
      resource<HistoryPage>(
        api,
        `${database(id)}/history?${new URLSearchParams({ hide_rollback: String(hide), ...(cursor ? { cursor } : {}) })}`,
        signal,
      ),
  };
}
