"use client";

import Link from "next/link";
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import { useQuery } from "@tanstack/react-query";
import { useAuth } from "@/components/auth-provider";
import { ResourceError, SelectField } from "@/components/resource-ui";
import { Button } from "@/components/ui/button";
import { EmptyState, LoadingState, StatusBadge } from "@/components/ui/primitives";
import { TableViewport } from "@/components/workspace-ui";
import { ApiError } from "@/lib/api/client";
import { migrationApi } from "@/lib/api/migrations";
import { resourceID } from "@/lib/api/resources";
import type { JobStatus } from "@/lib/api/types";
import { directionLabels, formatTime, pollInterval } from "@/lib/migrations";

const statuses: Record<JobStatus, string> = {
  PENDING: "Dalam antrean",
  RUNNING: "Berjalan",
  RETRY_WAIT: "Menunggu retry",
  SUCCESS: "Berhasil",
  FAILED: "Gagal",
  BLOCKED: "Tertahan",
  PARTIAL: "Sebagian selesai",
  PARTIALLY_REVERTED: "Sebagian dibatalkan",
  UNKNOWN: "Perlu pemeriksaan",
};

export function DatabaseJobs({ id }: { id: string }) {
  const { api } = useAuth();
  const params = useSearchParams();
  const pathname = usePathname();
  const router = useRouter();
  const rawStatus = params.get("job_status") ?? "";
  const status = Object.hasOwn(statuses, rawStatus) ? rawStatus : "";
  const cursor = params.get("job_cursor") ?? "";
  const jobs = useQuery({
    queryKey: ["database-jobs", id, status, cursor],
    queryFn: ({ signal }) => migrationApi(api).jobs(id, status, cursor, signal),
    refetchInterval: (query) =>
      pollInterval(undefined, query.state.error, query.state.fetchFailureCount),
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: true,
  });
  function navigate(nextStatus: string, nextCursor = "") {
    const query = new URLSearchParams(params.toString());
    query.set("database", id);
    query.delete("job_status");
    query.delete("job_cursor");
    if (nextStatus) query.set("job_status", nextStatus);
    if (nextCursor) query.set("job_cursor", nextCursor);
    router.push(`${pathname}?${query}`, { scroll: false });
  }
  const denied = jobs.error instanceof ApiError && [401, 403, 404].includes(jobs.error.status);
  return (
    <section aria-label="Daftar job" className="min-w-0 space-y-5">
      <h2 className="text-lg font-semibold">Job migration</h2>
      <p className="text-sm leading-6 text-ink-secondary">
        Pantau eksekusi dan attempt, termasuk yang gagal. Setiap halaman memuat maksimal 25 job.
      </p>
      <SelectField
        id="job-status"
        label="Status job"
        value={status}
        onChange={(event) => navigate(event.target.value)}
        className="sm:max-w-64"
      >
        <option value="">Semua status job</option>
        {Object.entries(statuses).map(([value, label]) => (
          <option key={value} value={value}>
            {label}
          </option>
        ))}
      </SelectField>
      {jobs.isError && <ResourceError error={jobs.error} retry={jobs.refetch} />}
      {jobs.isPending ? (
        <LoadingState />
      ) : jobs.data && !denied ? (
        <>
          <TableViewport label="Job migration">
            <table className="data-table min-w-[660px]">
              <caption className="sr-only">Eksekusi migration pada database</caption>
              <thead>
                <tr>
                  <th scope="col">Job</th>
                  <th scope="col">Operasi</th>
                  <th scope="col">Status</th>
                  <th scope="col">Progress committed</th>
                  <th scope="col">Waktu</th>
                </tr>
              </thead>
              <tbody>
                {jobs.data.jobs.map((job) => (
                  <tr key={job.job_id}>
                    <th
                      scope="row"
                      className="max-w-64 font-mono font-medium [overflow-wrap:anywhere]"
                    >
                      <Link
                        href={`/jobs/${resourceID(job.job_id)}`}
                        className="inline-flex min-h-11 items-center text-accent"
                      >
                        {job.job_id}
                      </Link>
                    </th>
                    <td>{directionLabels[job.direction]}</td>
                    <td>
                      <StatusBadge status={job.status} />
                    </td>
                    <td>
                      {job.committed_rows.toLocaleString("id-ID")} row ·{" "}
                      {job.committed_batches.toLocaleString("id-ID")} batch
                    </td>
                    <td>
                      <time dateTime={job.created_at}>{formatTime(job.created_at)}</time>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
            {!jobs.data.jobs.length && (
              <EmptyState
                title="Belum ada job yang ditampilkan"
                description="Job akan muncul setelah pengajuan disetujui dan dimasukkan ke antrean. Coba status lain jika perlu."
              />
            )}
          </TableViewport>
          <nav aria-label="Halaman job" className="flex flex-wrap gap-3">
            {jobs.data.next_cursor && (
              <Button variant="secondary" onClick={() => navigate(status, jobs.data.next_cursor!)}>
                Halaman berikutnya job
              </Button>
            )}
            <Button variant="ghost" disabled={jobs.isFetching} onClick={() => void jobs.refetch()}>
              Perbarui daftar job
            </Button>
          </nav>
        </>
      ) : null}
      {cursor && (
        <Button variant="secondary" onClick={() => navigate(status)}>
          Halaman pertama job
        </Button>
      )}
    </section>
  );
}
