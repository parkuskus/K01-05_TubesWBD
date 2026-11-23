"use client";

import Link from "next/link";
import { useRouter, useSearchParams } from "next/navigation";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { useAuth } from "@/components/auth-provider";
import { ActionButton, MigrationFrame, PlanDetails } from "@/components/migration-ui";
import {
  mutationMessage,
  MutationDialog,
  ResourceError,
  SelectField,
} from "@/components/resource-ui";
import { Button, buttonStyles } from "@/components/ui/button";
import { Badge, EmptyState, LoadingState, SqlField, TextField } from "@/components/ui/primitives";
import { ApiError } from "@/lib/api/client";
import { databaseApi } from "@/lib/api/databases";
import {
  migrationApi,
  type DraftInput,
  type MigrationDefinition,
  type ValidationReport,
} from "@/lib/api/migrations";
import { resourceID } from "@/lib/api/resources";
import { directionLabels } from "@/lib/migrations";

export function MigrationEditor({ id, migrationId }: { id: string; migrationId?: string }) {
  return (
    <MigrationFrame id={id}>
      {(database) =>
        migrationId ? (
          <ExistingEditor
            id={id}
            migrationId={migrationId}
            canEdit={database.capabilities.create_migration}
          />
        ) : database.capabilities.create_migration ? (
          <NewEditor id={id} />
        ) : (
          <EmptyState
            title="Akses ditolak"
            description="Akses View + Edit diperlukan untuk membuat migration."
          />
        )
      }
    </MigrationFrame>
  );
}

function NewEditor({ id }: { id: string }) {
  const { api } = useAuth();
  const params = useSearchParams();
  const reference = params.get("reference_schema") ?? "";
  const target = params.get("target_schema") ?? "";
  const fromDiff = !!(reference && target);
  const diff = useQuery({
    queryKey: ["databases", id, "schema-diff", reference, target],
    queryFn: ({ signal }) => databaseApi(api).diff(id, reference, target, signal),
    enabled: fromDiff,
    staleTime: 0,
  });
  const existingList = useQuery({
    queryKey: ["migrations", id],
    queryFn: ({ signal }) => migrationApi(api).list(id, signal),
    staleTime: 0,
  });
  const existingPending = existingList.data?.migrations?.find(
    (item) => item.state === "DRAFT" || item.state === "IN_REVIEW",
  );
  if (fromDiff && diff.isPending) return <LoadingState />;
  if (fromDiff && diff.isError) return <ResourceError error={diff.error} retry={diff.refetch} />;
  return (
    <EditorForm
      key={`${reference}/${target}`}
      id={id}
      existingPending={existingPending}
      initialSQL={diff.data?.sql}
      initialTitle={fromDiff ? `Sync ${target} with ${reference}` : undefined}
    />
  );
}

function ExistingEditor({
  id,
  migrationId,
  canEdit,
}: {
  id: string;
  migrationId: string;
  canEdit: boolean;
}) {
  const { api } = useAuth();
  const definition = useQuery({
    queryKey: ["migrations", id, migrationId],
    queryFn: ({ signal }) => migrationApi(api).get(id, migrationId, signal),
    staleTime: 0,
  });
  if (definition.isPending) return <LoadingState />;
  if (definition.isError)
    return <ResourceError error={definition.error} retry={definition.refetch} />;
  return (
    <EditorForm
      key={`${definition.data.id}/${definition.data.revision_id}`}
      id={id}
      definition={definition.data}
      canEdit={canEdit}
    />
  );
}

function EditorForm({
  id,
  definition,
  canEdit = true,
  existingPending,
  initialSQL,
  initialTitle,
}: {
  id: string;
  definition?: MigrationDefinition;
  canEdit?: boolean;
  existingPending?: MigrationDefinition;
  initialSQL?: string;
  initialTitle?: string;
}) {
  const { api } = useAuth();
  const migrations = migrationApi(api);
  const client = useQueryClient();
  const router = useRouter();
  const form = useRef<HTMLFormElement>(null);
  const [irreversible, setIrreversible] = useState(definition?.is_irreversible ?? false);
  const [mode, setMode] = useState(definition?.mode ?? "NORMAL");
  const [dirty, setDirty] = useState(false);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [fields, setFields] = useState<Record<string, string>>({});
  const [report, setReport] = useState<ValidationReport | null>(null);
  const [conflict, setConflict] = useState(false);
  const blockedByPending = !definition && !!existingPending;
  const editable =
    canEdit &&
    !blockedByPending &&
    (!definition || (!definition.ever_executed && definition.state === "DRAFT"));
  const history = useQuery({
    queryKey: ["migration-head", id],
    queryFn: ({ signal }) => migrations.history(id, false, "", signal),
    enabled: !!definition && canEdit,
    staleTime: 0,
  });
  const head = history.data?.active_head;
  const failedOrigin = definition
    ? history.data?.failed_forward_origins?.[definition.id]
    : undefined;
  const origin =
    failedOrigin ?? (definition ? history.data?.rollback_origins[definition.id] : undefined);
  const correctiveOrigin =
    (head?.unresolved_reason === "PARTIAL" || head?.unresolved_reason === "PARTIALLY_REVERTED") &&
    head.unresolved_execution_id
      ? head.unresolved_execution_id
      : undefined;
  const directions =
    !definition || !head || (head.unresolved_reason && !correctiveOrigin)
      ? []
      : definition.state === "DRAFT" && Number(definition.version) >= head.version + 1
        ? ["APPLY" as const]
        : definition.state === "LOCKED" &&
            definition.id === head.migration_id &&
            !definition.is_irreversible &&
            !head.unresolved_reason
          ? ["ROLLBACK" as const]
          : definition.state === "LOCKED" &&
              Number(definition.version) >= head.version + 1 &&
              origin &&
              !head.unresolved_reason
            ? ["FORWARD" as const]
            : [];
  const base = `/databases/${resourceID(id)}/migrations`;
  useEffect(() => {
    const first = form.current?.querySelector<HTMLElement>('[aria-invalid="true"]');
    first?.focus();
  }, [fields]);

  return (
    <div className="min-w-0 space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="min-w-0 text-lg font-semibold [overflow-wrap:anywhere]">
          {definition ? `v${definition.version} · ${definition.title}` : "Buat migration"}
        </h2>
        <Link href={base} className={buttonStyles({ variant: "ghost" })}>
          Semua migration
        </Link>
      </div>
      {definition && (
        <p className="text-sm [overflow-wrap:anywhere] text-ink-secondary">
          Revisi <span className="font-mono">{definition.revision_id}</span> ·{" "}
          <Badge>
            {definition.ever_executed
              ? "SQL terkunci"
              : definition.state === "IN_REVIEW"
                ? "Dalam review"
                : "Draft"}
          </Badge>
        </p>
      )}
      {!definition && existingPending && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-3 rounded-md bg-warning-surface p-4 text-sm leading-6 text-warning"
        >
          <p className="min-w-0 flex-1 [overflow-wrap:anywhere]">
            {existingPending.state === "DRAFT"
              ? `Sudah ada draft yang belum dieksekusi: v${existingPending.version} · ${existingPending.title}. Jangan membuat versi baru di atas draft tersebut; edit langsung draft v${existingPending.version} (judul, SQL, dan mode dapat diubah melalui Simpan draft) agar urutan versi tetap rapat tanpa lubang versi.`
              : `Pengajuan v${existingPending.version} · ${existingPending.title} masih dalam review (IN_REVIEW). Tunggu hingga proses review selesai atau kembali ke Draft sebelum membuat draft versi baru.`}
          </p>
          <Link href={`${base}/${resourceID(existingPending.id)}`} className={buttonStyles()}>
            {existingPending.state === "DRAFT"
              ? `Edit draft v${existingPending.version}`
              : `Lihat v${existingPending.version}`}
          </Link>
        </div>
      )}
      {definition?.ever_executed && (
        <p className="rounded-md bg-warning-surface p-4 text-sm leading-6 text-warning">
          Migration ini pernah dieksekusi. Perbaikan SQL harus dibuat sebagai migration baru.
        </p>
      )}
      {failedOrigin && (
        <p className="rounded-md border border-line p-4 text-sm leading-6 [overflow-wrap:anywhere] text-ink-secondary">
          Eksekusi {failedOrigin} gagal. Ajukan Forward untuk mencoba SQL asli dengan approval baru,
          atau{" "}
          <Link href={`${base}/new`} className="text-accent underline">
            buat migration pengganti
          </Link>{" "}
          jika SQL perlu diperbaiki.
        </p>
      )}
      {!editable && definition ? (
        <PlanDetails plan={definition} />
      ) : !blockedByPending ? (
        <form
          ref={form}
          className="min-w-0 space-y-5"
          onChange={() => {
            setDirty(true);
            setReport(null);
          }}
          onSubmit={async (event) => {
            event.preventDefault();
            if (pending || !editable || conflict) return;
            const values = new FormData(event.currentTarget);
            const text = (key: string) => String(values.get(key) ?? "").trim();
            const input: DraftInput = {
              title: text("title"),
              up_sql: text("up_sql"),
              down_sql: irreversible ? "" : text("down_sql"),
              is_irreversible: irreversible,
              irreversible_reason: irreversible ? text("irreversible_reason") : "",
              mode,
              compatibility_notes: text("compatibility_notes"),
              batch:
                mode === "BATCH"
                  ? {
                      table_schema: text("table_schema"),
                      table_name: text("table_name"),
                      primary_key_column: text("primary_key_column"),
                      scope_where: text("scope_where"),
                      batch_size: Number(values.get("batch_size")),
                    }
                  : null,
            };
            setPending(true);
            setError("");
            setFields({});
            try {
              const saved = definition
                ? await migrations.update(id, definition.id, definition.revision, input)
                : await migrations.create(id, input);
              if (!saved.id || !saved.revision_id)
                throw new ApiError("Respons draft tidak valid.", 200, "INVALID_RESPONSE");
              client.setQueryData(["migrations", id, saved.id], saved);
              await client.invalidateQueries({ queryKey: ["migrations", id], exact: true });
              setDirty(false);
              setReport(null);
              if (!definition) router.replace(`${base}/${resourceID(saved.id)}`);
            } catch (failure) {
              setError(mutationMessage(failure));
              if (failure instanceof ApiError) {
                if ([400, 422].includes(failure.status)) setFields(failure.fieldErrors);
                if (failure.status === 409) setConflict(true);
              }
            } finally {
              setPending(false);
            }
          }}
        >
          <fieldset
            disabled={pending || !editable || conflict}
            className="min-w-0 space-y-5 disabled:opacity-70"
          >
            <TextField
              id="migration-title"
              name="title"
              label="Judul migration"
              defaultValue={definition?.title ?? initialTitle ?? ""}
              required
              maxLength={200}
              error={fields.title}
            />
            <SqlField
              id="migration-up"
              name="up_sql"
              label="SQL up"
              defaultValue={definition?.up_sql ?? initialSQL ?? ""}
              required
              error={fields.up_sql}
              hint="SQL diperiksa dan diajukan untuk review sebelum masuk antrean."
            />
            <label className="flex min-h-11 items-center gap-3 text-sm">
              <input
                type="checkbox"
                name="is_irreversible"
                checked={irreversible}
                onChange={(event) => setIrreversible(event.target.checked)}
                className="size-4 accent-accent"
              />
              Irreversible
            </label>
            <fieldset hidden={!irreversible} disabled={!irreversible}>
              <TextField
                id="migration-reason"
                name="irreversible_reason"
                label="Alasan irreversible"
                defaultValue={definition?.irreversible_reason ?? ""}
                required
                error={fields.irreversible_reason}
                hint="Perubahan ini tidak dapat di-rollback atau dikompensasi."
              />
            </fieldset>
            <fieldset hidden={irreversible} disabled={irreversible}>
              <SqlField
                id="migration-down"
                name="down_sql"
                label="SQL down"
                defaultValue={definition?.down_sql ?? ""}
                required
                error={fields.down_sql}
                hint="Gunakan SQL pembatalan yang telah diperiksa, termasuk kebutuhan pemulihan data."
              />
            </fieldset>
            <SelectField
              id="migration-mode"
              name="mode"
              label="Mode eksekusi"
              value={mode}
              error={fields.mode}
              onChange={(event) => setMode(event.target.value as DraftInput["mode"])}
            >
              <option value="NORMAL">Biasa · satu transaksi</option>
              <option value="BATCH">Per batch · commit bertahap</option>
            </SelectField>
            <fieldset
              hidden={mode !== "BATCH"}
              disabled={mode !== "BATCH"}
              className="min-w-0 space-y-4 rounded-md border border-line p-4"
            >
              <p className="text-sm leading-6 text-ink-secondary">
                Gunakan satu UPDATE dengan key integer unik dan tidak berubah. Batch yang sudah
                committed tetap tersimpan jika batch berikutnya gagal.
              </p>
              <div className="grid gap-4 sm:grid-cols-2">
                <TextField
                  id="batch-schema"
                  name="table_schema"
                  label="Schema batch"
                  defaultValue={definition?.batch?.table_schema ?? "public"}
                  required
                  error={fields.table_schema ?? fields["batch.table_schema"]}
                />
                <TextField
                  id="batch-table"
                  name="table_name"
                  label="Tabel batch"
                  defaultValue={definition?.batch?.table_name ?? ""}
                  required
                  error={fields.table_name ?? fields["batch.table_name"]}
                />
                <TextField
                  id="batch-key"
                  name="primary_key_column"
                  label="Kolom key batch"
                  defaultValue={definition?.batch?.primary_key_column ?? "id"}
                  required
                  error={fields.primary_key_column ?? fields["batch.primary_key_column"]}
                />
                <TextField
                  id="batch-size"
                  name="batch_size"
                  label="Ukuran batch"
                  type="number"
                  min={1}
                  max={10000}
                  step={1}
                  defaultValue={definition?.batch?.batch_size ?? 10000}
                  required
                  error={fields.batch_size ?? fields["batch.batch_size"]}
                />
              </div>
              <SqlField
                id="batch-scope"
                name="scope_where"
                label="Kondisi cakupan batch"
                defaultValue={definition?.batch?.scope_where ?? ""}
                error={fields.scope_where ?? fields["batch.scope_where"]}
                hint="Opsional. Kondisi WHERE tanpa kata WHERE; kosong untuk seluruh row pada cakupan awal."
              />
            </fieldset>
            <TextField
              id="compatibility-notes"
              name="compatibility_notes"
              label="Catatan kompatibilitas aplikasi"
              defaultValue={definition?.compatibility_notes ?? ""}
              error={fields.compatibility_notes}
              hint="Jelaskan dampak schema/data pada aplikasi dan langkah pemeriksaan untuk leader."
            />
          </fieldset>
          {error && (
            <p role="alert" className="text-sm leading-6 text-danger">
              {error}
            </p>
          )}
          {editable && (
            <Button type="submit" disabled={pending || conflict}>
              {pending ? "Menyimpan…" : "Simpan draft"}
            </Button>
          )}
        </form>
      ) : null}
      {conflict && (
        <ActionButton
          action={async () => {
            await client.refetchQueries(
              { queryKey: ["migrations", id, definition?.id], exact: true },
              { throwOnError: true },
            );
            setConflict(false);
            setError("");
            setFields({});
            setReport(null);
          }}
        >
          Muat revisi terbaru
        </ActionButton>
      )}
      {definition && canEdit && (
        <section className="min-w-0 space-y-5 border-t border-line-soft pt-6">
          <h3 className="text-base font-semibold">Validasi & pengajuan review</h3>
          <p className="text-sm leading-6 text-ink-secondary">
            Validasi memeriksa revisi tersimpan. Keberhasilan SQL tidak menjamin kompatibilitas
            aplikasi; seluruh leader grup berakses, termasuk View Only, harus meninjau perubahan.
          </p>
          {dirty && (
            <p role="status" className="text-sm text-warning">
              Simpan perubahan sebelum validasi dan pengajuan review.
            </p>
          )}
          {history.isError && <ResourceError error={history.error} retry={history.refetch} />}
          {correctiveOrigin && definition.state === "DRAFT" && (
            <aside
              aria-label="Migration perbaikan"
              className="rounded-md bg-warning-surface p-4 text-sm leading-6 text-warning"
            >
              Database masih ditahan oleh execution{" "}
              <span className="font-mono [overflow-wrap:anywhere]">{correctiveOrigin}</span>. SQL
              baru ini diajukan sebagai migration perbaikan untuk kondisi data yang tersisa. Periksa
              data dan dampaknya bersama seluruh leader. Database tetap ditahan sampai perbaikan
              berhasil di-commit.
            </aside>
          )}
          {definition.state === "DRAFT" && (
            <ActionButton
              disabled={dirty || pending || conflict}
              action={async () => {
                setReport(null);
                setPending(true);
                try {
                  const next = await migrations.validate(id, definition.id);
                  if (
                    next.revision_id !== definition.revision_id ||
                    next.checksum !== definition.checksum
                  )
                    throw new ApiError("Revisi berubah.", 409, "REVISION_CONFLICT");
                  setReport(next);
                } finally {
                  setPending(false);
                }
              }}
            >
              Validasi revisi tersimpan
            </ActionButton>
          )}
          {report && (
            <div className="space-y-3 rounded-md border border-line p-4" role="status">
              <p className="text-sm font-semibold">
                {report.valid ? "Validasi lolos" : "Validasi belum lolos"}
              </p>
              <ul className="space-y-2 text-sm">
                {report.checks.map((check, index) => (
                  <li key={index} className={check.valid ? "text-ink-secondary" : "text-danger"}>
                    {check.valid ? "Lolos" : "Gagal"} · {check.message}
                  </li>
                ))}
                {report.warnings.map((warning, index) => (
                  <li key={`warning-${index}`} className="text-warning">
                    Perhatian · {warning}
                  </li>
                ))}
              </ul>
            </div>
          )}
          {(report?.valid || definition.state === "LOCKED") &&
            !dirty &&
            !conflict &&
            !history.isError &&
            !history.isFetching && (
              <div className="flex flex-wrap gap-3">
                {directions.map((direction) => (
                  <MutationDialog
                    key={direction}
                    title={`Ajukan ${directionLabels[direction]}`}
                    description={`Ajukan v${definition.version}, revisi ${definition.revision_id}, mode ${definition.mode}. Posisi aktif yang ditinjau: ${head?.execution_id || "awal"}. ${correctiveOrigin && direction === "APPLY" ? `Migration perbaikan ini terikat execution ${correctiveOrigin}; pastikan SQL sesuai kondisi data yang tersisa. ` : ""}Server memvalidasi SQL asli dan seluruh leader harus meninjau sebelum dapat masuk antrean.`}
                    trigger={
                      <Button>
                        Ajukan {directionLabels[direction]} untuk review
                      </Button>
                    }
                    submitLabel="Ajukan review"
                    onSubmit={async () => {
                      const request = await migrations.requestOperation(id, {
                        migration_id: definition.id,
                        revision: definition.revision,
                        direction,
                        expected_head: head!.execution_id,
                        ...(direction === "FORWARD"
                          ? { origin_execution_id: origin }
                          : correctiveOrigin
                            ? { origin_execution_id: correctiveOrigin }
                            : {}),
                      });
                      if (!request.id)
                        throw new ApiError("Respons review tidak valid.", 200, "INVALID_RESPONSE");
                      router.push(`/operation-requests/${resourceID(request.id)}`);
                    }}
                  />
                ))}
              </div>
            )}
        </section>
      )}
    </div>
  );
}
