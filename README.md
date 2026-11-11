# IF3110 Database Management & Migration Platform (Teras Data)

Aplikasi web manajemen koneksi PostgreSQL, database schema & data viewer read-only, schema diff, serta alur migration berbasis approval dan background execution worker untuk Tugas Besar IF3110 Pengembangan Aplikasi Berbasis Web (Milestone 1 & Milestone 2).

## Arsitektur & Tech Stack

- **Backend API & CLI (Go `go1.23+`, PostgreSQL `pgx/v5`)**:
  - `cmd/web`: HTTP JSON API server dalam mode `APIOnly: true` (port default `:8080`, tanpa HTML renderer M1).
  - `cmd/worker`: Proses background execution worker asinkron untuk antrean job durable, session advisory lock per target, ordinary & batch executor, serta crash reconciliation.
  - `cmd/migrate`: CLI migrasi schema database platform (`db/migrations/*.sql`) dengan PostgreSQL advisory lock (`9142203110`) dan ledger SHA-256 (`platform_schema_migrations`).
  - `cmd/import-m1`: CLI dry-run & cutover provenance dari riwayat Milestone 1 (`if3110_platform.migration_history`) ke definisi/evidence Milestone 2.
  - `cmd/seedbench`: Generator dataset deterministik untuk benchmark dataset besar (`PERF-01`) pada schema benchmark terisolasi.
- **Frontend SPA (`frontend/`, Next.js 16 + React 19 + TypeScript + Tailwind CSS + TanStack Query)**:
  - Berjalan di `:3000` dan meneruskan request `/api/*` secara same-origin proxy ke Go API server (`GO_API_ORIGIN`, default `http://127.0.0.1:8080`) melalui [`frontend/next.config.ts`](frontend/next.config.ts) agar session cookie & token CSRF tetap bekerja lintas endpoint.
- **Keamanan & Observability**:
  - Password hashing dengan `bcrypt`, enkripsi kredensial target database dengan AES-256-GCM, serta proteksi CSRF (`gorilla/csrf`) via header `X-CSRF-Token`.
  - Seluruh entrypoint backend (`cmd/web`, `cmd/worker`, `cmd/migrate`, `cmd/import-m1`) menginisialisasi `telemetry.Setup` (`log/slog` JSON + OpenTelemetry tracing + redaksi literal SQL & kredensial PostgreSQL URL).

## Fitur Utama Milestone 2

- **Autentikasi, Sesi, & RBAC Berbasis Grup**:
  Login berbasis sesi PostgreSQL (`idle timeout` 30 menit, `absolute timeout` 12 jam, rotasi token berkala). Platform Admin mengelola akun pengguna, grup, *group leader*, keanggotaan, dan grant akses database (`View Only` / `View + Edit`) tanpa memperoleh akses baca/eksekusi implisit ke target DB.
- **Manajemen Koneksi & Pemisahan Revisi Identitas Fisik**:
  Metadata koneksi dan password target disimpan terenkripsi AES-256-GCM. Pembaruan `name` atau rotasi kredensial pada target fisik (`host`, `port`, `database_name`) yang sama **tidak** menaikkan `database_connections.revision`, sedangkan perubahan identitas fisik ditolak bila masih terdapat job aktif, request terapprove/queued, atau *execution gate* yang menggantung.
- **Database Schema & Data Viewer + Schema Diff (Bonus)**:
  Eksplorasi schema, tabel, kolom, constraint, index, dan pagination data read-only, serta pratinjau schema diff & auto-draft SQL tanpa mengeksekusi SQL target.
- **Workflow Migration M2 (Definition → Approval → Queue → Worker)**:
  Revisi SQL bersifat append-only dan definisi menjadi `LOCKED` saat dieksekusi. Pengajuan operasi (`APPLY`, `ROLLBACK`, `FORWARD`, `RESUME`, `COMPENSATE`) mewajibkan persetujuan seluruh grup ber-grant (`group_leader`), revalidasi pre-eksekusi, dan revalidasi live policy/grant/leader pada setiap batas batch.
- **Cutover M1 → M2**:
  Route HTML M1 telah dinonaktifkan oleh `APIOnly: true`, namun riwayat lama M1 tetap dapat dibaca serta diimpor secara deterministik menggunakan `cmd/import-m1`.

## Struktur Direktori

```text
cmd/
  import-m1/         CLI dry-run & cutover baseline riwayat M1 → M2
  migrate/           CLI migrasi schema database platform (versioned + SHA-256 checksum)
  seedbench/         Generator & kalibrator dataset deterministik untuk benchmark PERF-01
  web/               Entrypoint HTTP API server (APIOnly: true)
  worker/            Entrypoint background worker antrean job durable & batch executor
db/
  migrations/        Skrip SQL schema platform ter-embed (0001..0020) dan migration runner
docs/
  milestone-2/       Dokumentasi arsitektur worker, recovery runbook, log/span, & benchmark
frontend/            Next.js 16 SPA (UI workspace, auth, admin, viewer, migration, jobs, history)
internal/
  api/               JSON API handlers (/api/v1/*) untuk auth, platform, database, definition, approval, jobs/history
  approval/          Operation request, full-group leader approval, planner, dan live revalidator
  auth/              Autentikasi password, manajemen sesi PostgreSQL, dan middleware CSRF
  config/            Pembacaan konfigurasi environment & file .env
  contracts/         Kontrak domain & DTO lintas package (ExecutionPlan, JobQueue, CommitEvidence, dll.)
  database/          Penyimpanan koneksi DB target (AES-256-GCM), viewer read-only, dan schema diff
  definition/        Penyimpanan definisi/revisi migration M2 dan static validator (max batch size 10.000)
  execution/         Worker runtime, target advisory lock, ordinary/batch executor, compensation, & recovery
  jobs/              Antrean job durable PostgreSQL (FOR UPDATE SKIP LOCKED + advisory xact lock), heartbeat, & retry
  legacy/            Preview & import provenance riwayat migration M1 (idempotent)
  migration/         Service/ledger M1 dan dukungan pembacaan riwayat read-only M1
  platform/          Layanan domain users, groups, memberships, leaders, dan policy version
  platformui/        Komponen/handler UI platform legacy (dinonaktifkan saat APIOnly: true)
  telemetry/         Instrumentasi structured JSON logging (slog), OTel tracing, & redaksi SQL/PostgreSQL URL
  ui/                Template/aset UI shared package
  web/               Router HTTP utama, middleware keamanan, CORS origin, dan cutover API-only
scripts/
  setup-test-dbs.sh/.ps1     Provisioning database disposable untuk integration test PostgreSQL
  run-benchmark.sh/.ps1      Runner kalibrasi & benchmark PERF-01 (>1s full-row, <=10k batch, RSS)
web/static/          File CSS statis legacy
```

## Prasyarat

- Go `1.23+` (diuji di CI dengan `go.mod` / Go `1.23+`)
- Node.js `>= 24.0.0` dan `npm` (untuk `frontend/`)
- PostgreSQL `16` (lokal atau container)

## Cara Menjalankan Aplikasi (Go API + Worker + Next.js SPA)

### 1. Konfigurasi `.env` Backend

Salin template konfigurasi backend di root repositori:

```bash
cp .env.example .env
```

Buat dua kunci acak 32-byte (64 karakter hex) yang **berbeda** untuk `CSRF_AUTH_KEY` dan `DATABASE_CREDENTIAL_KEY`:

```bash
openssl rand -hex 32
```

Contoh konfigurasi minimal `.env` development:

```env
PORT=8080
APP_ENV=development
FRONTEND_ORIGIN=http://localhost:3000
PLATFORM_DATABASE_URL=postgres://platform_app:YOUR_PASSWORD@localhost:5432/platform_dev?sslmode=disable
SECURE_COOKIES=false
CSRF_AUTH_KEY=<64-karakter-hex>
DATABASE_CREDENTIAL_KEY=<64-karakter-hex-berbeda>
INITIAL_ADMIN_USERNAME=admin
INITIAL_ADMIN_PASSWORD=admin12345
```

> Untuk mode production (`APP_ENV=production`), `SECURE_COOKIES` wajib `true` dan `FRONTEND_ORIGIN` wajib berupa origin `https://...` tanpa credentials maupun path.

### 2. Terapkan Migrasi Platform & Jalankan Backend

```bash
go mod download

# 1. Terapkan seluruh skrip migrasi metadata platform (wajib sebelum worker)
go run ./cmd/migrate        # atau: make migrate

# 2. Jalankan HTTP JSON API server pada :8080 (Terminal 1)
go run ./cmd/web            # atau: make run

# 3. Jalankan background execution worker terpisah (Terminal 2)
go run ./cmd/worker         # atau: make worker
```

> Saat `cmd/web` dijalankan pertama kali dengan tabel `users` masih kosong serta `INITIAL_ADMIN_USERNAME` + `INITIAL_ADMIN_PASSWORD` terisi, akun admin awal otomatis dibuat.

### 3. Jalankan Frontend Next.js SPA (`frontend/`)

Salin konfigurasi environment frontend:

```bash
cp frontend/.env.example frontend/.env
```

Pastikan `GO_API_ORIGIN` menunjuk ke alamat backend Go (default `http://127.0.0.1:8080`), lalu jalankan frontend pada Terminal 3:

```bash
cd frontend
npm ci

# Mode development (:3000)
npm run dev

# Atau mode production build + start (:3000)
npm run build
npm run start
```

### 4. Buka di Browser

Akses **`http://localhost:3000/login`** melalui Next.js SPA (bukan `http://localhost:8080/login`, karena `cmd/web` berjalan dalam mode `APIOnly: true` dan hanya melayani `/api/*` & `/api/v1/*`).

## Variabel Environment

### Backend Go (`internal/config/config.go`)

| Variabel | Default | Keterangan |
| :--- | :--- | :--- |
| `PLATFORM_DATABASE_URL` | *(Wajib)* | DSN PostgreSQL untuk metadata platform |
| `CSRF_AUTH_KEY` | *(Wajib)* | Kunci hex 64 karakter (32 byte) untuk validasi token CSRF |
| `DATABASE_CREDENTIAL_KEY` | *(Wajib)* | Kunci hex 64 karakter (32 byte, harus berbeda dari `CSRF_AUTH_KEY`) untuk AES-256-GCM |
| `PORT` | `8080` | Port HTTP API server (`cmd/web`) |
| `APP_ENV` | `development` | `development`, `test`, atau `production` |
| `SECURE_COOKIES` | `false` | Wajib `true` saat `APP_ENV=production` |
| `FRONTEND_ORIGIN` | `http://localhost:3000` (`development`) | Origin SPA yang diizinkan untuk request lintas origin (`https://...` saat `production`) |
| `INITIAL_ADMIN_USERNAME` | *(Opsional)* | Username bootstrap admin awal jika tabel `users` kosong |
| `INITIAL_ADMIN_PASSWORD` | *(Opsional)* | Password admin awal (wajib diisi bersama username, minimal 8 karakter) |
| `WORKER_ID` | `<hostname>-<pid>` | Identitas unik worker di antrean & `job_attempts` |
| `WORKER_CONCURRENCY` | `2` | Jumlah goroutine worker paralel lintas database target berbeda (`>= 1`) |
| `WORKER_POLL_INTERVAL` | `1s` | Interval polling antrean ketika belum ada job due (`> 0`) |
| `JOB_LEASE_DURATION` | `30s` | Masa berlaku lease klaim job (`jobs.lease_expires_at`, `> 0`) |
| `JOB_HEARTBEAT_INTERVAL` | `10s` | Interval heartbeat perpanjangan lease (harus `< JOB_LEASE_DURATION`) |
| `JOB_MAX_RETRIES` | `3` | Batas default pengulangan attempt gagal sementara (`>= 0`) |
| `TARGET_EXECUTION_TIMEOUT` | `10m` | Timeout eksekusi koneksi target per attempt (`> 0`) |

### Frontend (`frontend/next.config.ts`)

| Variabel | Default | Keterangan |
| :--- | :--- | :--- |
| `GO_API_ORIGIN` | `http://127.0.0.1:8080` | Origin backend Go tempat `/api/:path*` diteruskan oleh Next.js rewrites |

### Benchmark (`cmd/seedbench` & `scripts/run-benchmark.*`)

| Variabel | Default | Keterangan |
| :--- | :--- | :--- |
| `BENCHMARK_TARGET_DATABASE_URL` / `BENCHMARK_DATABASE_URL` / `TARGET_TEST_DATABASE_URL` | *(Wajib eksplisit)* | DSN database target **disposable** (bukan `platform`/`platform_test`; password disamarkan pada log/konsol) |

## Daftar Route Utama

### Next.js SPA Routes (`:3000`)

- `/login`: Halaman login & bootstrap sesi + CSRF.
- `/` : Ringkasan workspace & daftar database yang dapat diakses.
- `/connections`: Manajemen koneksi database target (Platform Admin).
- `/databases/{id}`: Schema browser & read-only table data viewer.
- `/databases/{id}/schema-diff`: Pratinjau schema diff & generate draft SQL.
- `/databases/{id}/migrations`, `/migrations/new`, `/migrations/{migrationId}`: Daftar definisi/revisi M2, validasi statis, submit operation request, & approval seluruh grup.
- `/databases/{id}/history`: Riwayat commit linear (`if3110_platform.migration_history_v2`), filter *Hide rollback*, dan aksi `ROLLBACK`.
- `/jobs/{id}` & `/operation-requests/{id}`: Detail progres eksekusi job (termasuk batch checkpoint) serta detail review approval.
- `/activity`: Aktivitas eksekusi/audit lintas database.
- `/platform/users`, `/platform/groups`, `/platform/groups/{id}`: Administrasi akun, grup, leader, & grant database (Platform Admin).

### JSON API Routes (`cmd/web`, prefix `/api/v1` via proxy `/api/*`)

Semua mutasi (`POST`/`PATCH`/`PUT`/`DELETE`) membutuhkan sesi aktif dan header `X-CSRF-Token` dari `GET /api/v1/csrf`.

| Kelompok Endpoint | Fungsi |
| :--- | :--- |
| `GET /api/v1/csrf`, `POST /api/v1/login`, `POST /api/v1/logout`, `GET /api/v1/me` | Bootstrap CSRF token dan autentikasi sesi pengguna |
| `GET/POST /api/v1/users`, `GET/POST/PATCH/DELETE /api/v1/groups*` | Administrasi user, grup, anggota, leader, dan grant DB (Platform Admin) |
| `GET/POST/PATCH/DELETE /api/v1/connections*`, `POST /api/v1/connections/{id}/test` | CRUD metadata koneksi & uji konektivitas (Platform Admin; password never returned) |
| `GET /api/v1/databases*`, `/schemas`, `/tables`, `/table`, `/data`, `/schema-diff` | Daftar database ber-grant & eksplorasi schema/data read-only |
| `GET/POST/PATCH /api/v1/databases/{id}/migrations*`, `POST .../validate` | Definisi/revisi M2 append-only & static validation (`max batch size = 10.000`) |
| `GET/POST /api/v1/databases/{id}/operation-requests`, `GET/POST /api/v1/operation-requests/{requestId}*` | Pengajuan request, approval seluruh leader grup, planning, & enqueue job idempoten |
| `GET /api/v1/databases/{id}/jobs`, `GET /api/v1/jobs/{jobId}`, `GET /api/v1/databases/{id}/history` | Bounded SQL pagination untuk daftar job, attempt timeline, status `UNKNOWN`/`PARTIAL`, & riwayat migrasi |

## Cutover M1 → M2 (`cmd/import-m1`)

Hentikan penulis/eksekutor M1 sebelum cutover. Jalankan dry-run terlebih dahulu (tidak menjalankan SQL M1):

```bash
go run ./cmd/migrate
go run ./cmd/import-m1 --database-id 12
```

Jika laporan sudah sesuai, jalankan apply dengan ID platform admin eksplisit:

```bash
go run ./cmd/import-m1 --database-id 12 --actor-id 1 --apply
```

`cmd/import-m1` kini memakai `telemetry.Setup("teras-data-import-m1", os.Stderr, os.Stderr)` sehingga ringkasan CLI tetap bersih di `stdout` sementara log JSON terstruktur & OpenTelemetry span tertulis ke `stderr` dengan redaksi aman.

## Worker Runtime, Mode Batch, Recovery, & Benchmark (`PERF-01`)

- **Serialisasi Klaim & Target Session Lock**: `PostgresJobStore.ClaimNextDue` memakai `pg_try_advisory_xact_lock` per `database_id` dan `FOR UPDATE SKIP LOCKED` agar tidak pernah terjadi dua job `RUNNING` bersamaan untuk satu `database_id`. Di sisi DB target, worker memegang *session-level advisory lock* (`pg_try_advisory_lock(0x49463331, HashDatabaseLockKey(current_database()))`) sehingga dua alias koneksi menuju database fisik yang sama tetap saling mengunci.
- **Ledger & Tabel Metadata Target (`if3110_platform.*`)**:
  - Mode Biasa (`NORMAL`) & Batch (`BATCH`) mencatat hasil atomik di `if3110_platform.migration_history_v2`, bukti commit idempoten di `if3110_platform.execution_commits`, dan status head/gate aktif di `if3110_platform.database_migration_state`.
  - Mode Batch membekukan cakupan PK di `if3110_platform.batch_scopes` & `if3110_platform.batch_scope_rows`, progres cursor di `if3110_platform.batch_checkpoints`, serta snapshot pra/pasca-eksekusi per baris di `if3110_platform.batch_recovery_rows`.
- **Pemulihan Gate & Revalidasi Batas Batch**:
  - Job `UNKNOWN` direklaim otomatis sesuai jadwal oleh `ClaimNextDue` dan direkonsiliasi dari `if3110_platform.execution_commits` / `batch_checkpoints` sebelum `revalidateUnderLock` dijalankan.
  - Gate `PARTIAL` / `PARTIALLY_REVERTED` dipulihkan lewat `RESUME`, `COMPENSATE` (verifikasi post-image dengan `FOR UPDATE OF r, t`, menolak modifikasi eksternal lewat `UNSAFE_BATCH_COMPENSATION`), atau `FORWARD` korektif dengan `origin_execution_id`. Setelah definisi `LOCKED` gagal secara terminal (`FAILED`), definisi versi pengganti berikutnya tetap dapat melanjutkan rantai dari `active_head`.
  - Perubahan policy, revisi koneksi fisik, grant grup, atau status *group leader* di tengah batch (`nextBatchNo > 1`) menghentikan eksekusi secara bersih menjadi `PARTIAL` / `PARTIALLY_REVERTED`.
- **Benchmark >1 Detik (`PERF-01`)**:
  ```powershell
  # PowerShell (wajib arahkan ke DB target disposable, bukan DB platform)
  $env:BENCHMARK_TARGET_DATABASE_URL = "postgres://platform_app:YOUR_PASSWORD@localhost:5432/target_test_a?sslmode=disable"
  ./scripts/run-benchmark.ps1 -Rows 1000000
  ```
  ```bash
  # Bash (Linux / macOS / WSL)
  BENCHMARK_TARGET_DATABASE_URL="postgres://platform_app:YOUR_PASSWORD@localhost:5432/target_test_a?sslmode=disable" \
    ./scripts/run-benchmark.sh 1000000
  ```
  Detail arsitektur worker, *recovery runbook*, konfigurasi benchmark `BatchSize = 10,000` (full-row 1M + jalur E2E worker + pelaporan OS Process RSS), contoh log JSON & span, serta daftar *failure drills* nyata PostgreSQL tersedia di [`docs/milestone-2/worker-and-benchmark-evidence.md`](docs/milestone-2/worker-and-benchmark-evidence.md).

## Pengujian (Backend & Frontend)

```bash
# Backend: static vet & seluruh unit test (tanpa PostgreSQL eksternal)
go vet ./...
make test-unit

# Backend: full PostgreSQL integration suite (zero SKIP gate aktif di CI)
./scripts/setup-test-dbs.sh
PLATFORM_TEST_DATABASE_URL="postgres://platform_app:platform_dev_password@localhost:5432/platform_test?sslmode=disable" \
TEST_PLATFORM_DATABASE_URL="postgres://platform_app:platform_dev_password@localhost:5432/platform_test?sslmode=disable" \
TARGET_TEST_DATABASE_URL="postgres://platform_app:platform_dev_password@localhost:5432/target_test_a?sslmode=disable" \
TARGET_TEST_DATABASE_B_URL="postgres://platform_app:platform_dev_password@localhost:5432/target_test_b?sslmode=disable" \
BENCHMARK_DATABASE_URL="postgres://platform_app:platform_dev_password@localhost:5432/target_test?sslmode=disable" \
MIGRATION_READONLY_TEST_DATABASE_URL="postgres://platform_app:platform_dev_password@localhost:5432/target_test?sslmode=disable" \
TELEMETRY_TEST_DATABASE_URL="postgres://platform_app:platform_dev_password@localhost:5432/platform_test?sslmode=disable" \
  go test -p 1 -race -count=1 -v ./db/migrations/... ./internal/...

# Frontend (Next.js SPA): lint, typecheck, unit/component test, & production build
make frontend-check
```

## Kontributor

| Nama | NIM |
| :--- | :---: |
| Kevin Wirya Valerian | 13524019 |
| Emilio Justin | 13524043 |
| Muhammad Aufar Rizqi Kusuma | 13524061 |
