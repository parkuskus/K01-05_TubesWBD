"use client";

import Link from "next/link";
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import { useQuery } from "@tanstack/react-query";
import { useAuth } from "@/components/auth-provider";
import { MigrationFrame } from "@/components/migration-ui";
import { ResourceError } from "@/components/resource-ui";
import { Button } from "@/components/ui/button";
import { EmptyState, LoadingState, SqlField, StatusBadge } from "@/components/ui/primitives";
import { DetailRow } from "@/components/workspace-ui";
import { migrationApi } from "@/lib/api/migrations";
import { resourceID } from "@/lib/api/resources";
import { directionLabels, formatTime } from "@/lib/migrations";

export function HistoryWorkspace({ id }: { id: string }) {
  return (
    <MigrationFrame id={id} section="history">
      {() => <HistoryList id={id} />}
    </MigrationFrame>
  );
}

function HistoryList({ id }: { id: string }) {
  const { api } = useAuth();
  const params = useSearchParams();
  const router = useRouter();
  const pathname = usePathname();
  const hide = params.get("hide_rollback") === "true";
  const cursor = params.get("cursor") ?? "";
  const history = useQuery({
    queryKey: ["history", id, hide, cursor],
    queryFn: ({ signal }) => migrationApi(api).history(id, hide, cursor, signal),
  });
  function navigate(hidden: boolean, next = "") {
    router.push(
      `${pathname}?${new URLSearchParams({ hide_rollback: String(hidden), ...(next ? { cursor: next } : {}) })}`,
      { scroll: false },
    );
  }
  return (
    <div className="min-w-0 space-y-5">
      <h2 className="text-lg font-semibold">History eksekusi</h2>
      <p className="text-sm leading-6 text-ink-secondary">
        Semua attempt sukses dan gagal. Hide rollback menyembunyikan eksekusi sukses beserta
        rollback sukses yang membatalkannya. Attempt gagal tetap ditampilkan.
      </p>
      <label className="flex min-h-11 items-center gap-3 text-sm">
        <input
          type="checkbox"
          className="size-4 accent-accent"
          checked={hide}
          onChange={(event) => navigate(event.target.checked)}
        />
        Hide rollback
      </label>
      {history.isPending ? (
        <LoadingState />
      ) : history.isError ? (
        <ResourceError error={history.error} retry={history.refetch} />
      ) : (
        <>
          {!history.data.events.length ? (
            <EmptyState
              title="Belum ada history yang ditampilkan"
              description="Attempt yang selesai akan muncul di sini sesuai filter yang dipilih."
            />
          ) : (
            <ol className="min-w-0 space-y-4">
              {history.data.events.map((event) => (
                <li key={event.record_id} className="min-w-0">
                  <details className="min-w-0 rounded-md border border-line p-5">
                    <summary className="min-h-11 cursor-pointer text-sm leading-7 font-medium [overflow-wrap:anywhere]">
                      v{event.version} · {directionLabels[event.direction]} · {event.execution_id}
                      <span className="ml-3 inline-block">
                        <StatusBadge status={event.status} />
                      </span>
                      <time
                        dateTime={event.event_time}
                        className="ml-3 font-normal text-ink-secondary"
                      >
                        {formatTime(event.event_time)}
                      </time>
                    </summary>
                    <dl className="divide-y divide-line-soft">
                      <DetailRow label="Migration ID">{event.migration_id}</DetailRow>
                      <DetailRow label="Execution ID">{event.execution_id}</DetailRow>
                      <DetailRow label="Record ID">{event.record_id}</DetailRow>
                      {event.attempt_id && (
                        <DetailRow label="Attempt">
                          {event.attempt_no} · {event.attempt_id}
                        </DetailRow>
                      )}
                      <DetailRow label="Status">
                        {event.status}
                        {event.attempt_status ? ` · ${event.attempt_status}` : ""}
                      </DetailRow>
                      <DetailRow label="Revisi">{event.revision_id}</DetailRow>
                      <DetailRow label="Actor">{event.actor_id}</DetailRow>
                      <DetailRow label="Mode">{event.mode}</DetailRow>
                      {event.started_at && (
                        <DetailRow label="Mulai">{formatTime(event.started_at)}</DetailRow>
                      )}
                      {event.finished_at && (
                        <DetailRow label="Selesai">{formatTime(event.finished_at)}</DetailRow>
                      )}
                      {event.error_code && (
                        <DetailRow label="Kode error">{event.error_code}</DetailRow>
                      )}
                      <DetailRow label="Request ID">
                        {event.request_id || "Tidak tersedia"}
                      </DetailRow>
                      <DetailRow label="Checksum plan">
                        {event.plan_checksum || "Tidak tersedia"}
                      </DetailRow>
                      {event.reverts_execution_id && (
                        <DetailRow label="Membatalkan execution">
                          {event.reverts_execution_id}
                        </DetailRow>
                      )}
                      {event.job_id && (
                        <DetailRow label="Job">
                          <Link
                            href={`/jobs/${resourceID(event.job_id)}`}
                            className="inline-flex min-h-11 items-center text-accent"
                          >
                            {event.job_id}
                          </Link>
                        </DetailRow>
                      )}
                    </dl>
                    {event.executed_sql ? (
                      <SqlField
                        id={`history-${event.record_id}`}
                        label={
                          event.sql_capture === "COMMIT_PROOF"
                            ? "SQL pada catatan commit"
                            : "Snapshot SQL attempt"
                        }
                        value={event.executed_sql}
                        readOnly
                      />
                    ) : (
                      <p className="mt-4 text-sm leading-6 text-ink-secondary">
                        {event.sql_capture === "NOT_EXECUTED"
                          ? "Tidak ada SQL migration yang dijalankan pada attempt ini."
                          : "Snapshot SQL yang benar-benar dijalankan tidak dapat dibuktikan untuk record ini."}
                      </p>
                    )}
                    {event.sql_capture === "DISPATCHED" && (
                      <p className="mt-3 text-sm leading-6 text-ink-secondary">
                        SQL dikirim untuk dicoba. Status attempt menentukan hasilnya; pengiriman
                        tidak membuktikan commit.
                      </p>
                    )}
                    {event.sql_capture === "COMMIT_PROOF" && (
                      <p className="mt-3 text-sm leading-6 text-ink-secondary">
                        Salinan SQL yang tersimpan saat commit. Rincian query per batch dari data
                        lama mungkin tidak tersedia.
                      </p>
                    )}
                    {event.statements.some((statement) => statement.parameters.length > 0) && (
                      <SqlField
                        id={`parameters-${event.record_id}`}
                        label="Parameter SQL per statement"
                        value={JSON.stringify(
                          event.statements.map(({ parameters }) => parameters),
                          null,
                          2,
                        )}
                        readOnly
                      />
                    )}
                    {event.legacy_sql && (
                      <SqlField
                        id={`legacy-${event.record_id}`}
                        label="SQL legacy (belum terverifikasi sebagai SQL eksekusi)"
                        value={event.legacy_sql}
                        readOnly
                      />
                    )}
                  </details>
                </li>
              ))}
            </ol>
          )}
          <div className="flex flex-wrap gap-3">
            {history.data.next_cursor && (
              <Button variant="secondary" onClick={() => navigate(hide, history.data.next_cursor!)}>
                Halaman berikutnya
              </Button>
            )}
            <Button
              variant="ghost"
              disabled={history.isFetching}
              onClick={() => void history.refetch()}
            >
              Perbarui history
            </Button>
          </div>
        </>
      )}
      {cursor && (
        <Button variant="secondary" onClick={() => navigate(hide)}>
          Halaman pertama
        </Button>
      )}
      <Link
        href={`/activity?database=${resourceID(id)}`}
        className="inline-flex min-h-11 items-center text-sm text-accent"
      >
        Lihat review dan job
      </Link>
    </div>
  );
}
