# Teras Data — IF3110 Milestone 2

Platform pengelolaan koneksi PostgreSQL, viewer schema/data read-only, dan SQL migration dengan approval seluruh grup serta eksekusi asynchronous. Repository ini melanjutkan Milestone 1.

## Stack dan proses

- **Go API** (`cmd/web`, default `:8080`): session, CSRF, RBAC, administrasi, viewer, definisi/review, enqueue, job/history. Runtime memakai `APIOnly: true`.
- **Go worker** (`cmd/worker`): antrean PostgreSQL persisten, target session advisory lock, transaksi biasa/batch, checkpoint, retry dan rekonsiliasi bukti commit.
- **Next.js SPA** (`frontend`, default `:3000`): Next 16, React 19, TypeScript, Tailwind v4 dan TanStack Query. Navigasi dan pembaruan data menggunakan API Go.
- **PostgreSQL**: database platform menyimpan metadata, sesi dan queue; database target menyimpan data pengguna serta proof/history/checkpoint eksekusi.
- Password akun memakai bcrypt; password koneksi target dienkripsi AES-256-GCM. Structured JSON logs dan OpenTelemetry console exporter tersedia pada API/worker.

Prasyarat: Go sesuai [`go.mod`](go.mod) (minimum 1.23), Node.js **24+**, npm, PostgreSQL **16+** dan Python 3 untuk guard fixture browser (atau Docker Desktop untuk menjalankan seluruh stack dengan satu perintah `docker compose up --build -d`).

## Menjalankan dengan Docker Compose (1 Perintah)

Pastikan Docker Desktop aktif, lalu jalankan dari root repository:

```bash
docker compose up --build -d
```

Buka **http://localhost:3000/login** (akun administrator awal: `admin` / `admin12345`). Container PostgreSQL 16 otomatis menyiapkan database platform (`platform_demo`), database target demo (`target_demo_a`, `target_demo_b`, `target_demo_m1`), serta role `platform_app` (`demo_app_password_2026`) dan `platform_readonly` (`demo_ro_password_2026`). Untuk melihat log JSON & span OpenTelemetry dari API dan worker:

```bash
docker compose logs -f web worker
```

## Menjalankan development

Jalankan perintah berikut dari root repository. Siapkan database platform kosong dan role yang dapat membuat tabel/schema. Gunakan database target yang berbeda; role target memerlukan izin SQL migration dan metadata `if3110_platform`.

```bash
cp .env.example .env
cp frontend/.env.example frontend/.env.local
openssl rand -hex 32
openssl rand -hex 32
```

Isi `.env` dengan konfigurasi lokal. Dua hasil `openssl` digunakan sebagai **dua key berbeda**:

```dotenv
PORT=8080
APP_ENV=development
FRONTEND_ORIGIN=http://localhost:3000
PLATFORM_DATABASE_URL=postgres://platform_app:YOUR_PASSWORD@localhost:5432/platform_dev?sslmode=disable
SECURE_COOKIES=false
CSRF_AUTH_KEY=<64-karakter-hex>
DATABASE_CREDENTIAL_KEY=<64-karakter-hex-berbeda>
INITIAL_ADMIN_USERNAME=admin
INITIAL_ADMIN_PASSWORD=<password-lokal-minimal-8-karakter>
```

`frontend/.env.local` memuat `GO_API_ORIGIN=http://127.0.0.1:8080`. Environment proses mengungguli `.env` backend. Jangan membagikan `.env`, cookie, password, atau key.

```bash
go mod download
make frontend-install
make migrate
```

Lalu jalankan **tiga terminal** dari root:

```bash
# Terminal 1: API
make run
```

```bash
# Terminal 2: worker
make worker
```

```bash
# Terminal 3: SPA
make frontend-dev
```

Buka **http://localhost:3000/login**. URL `:8080/login` bukan halaman UI M2. Admin awal dibuat oleh API hanya saat tabel pengguna kosong. API dan worker saat ini sama-sama menjalankan migration runner berledger/checksum dan advisory lock saat startup; `make migrate` memungkinkan upgrade diperiksa dahulu.

## Build dan production

```bash
# Rewrites tujuan API dibekukan ketika Next melakukan build.
GO_API_ORIGIN=http://127.0.0.1:8080 make frontend-build
make frontend-start
go build ./...
```

`frontend-start` menjalankan hasil build Next, tetap membutuhkan API dan worker terpisah. Tidak ada static export yang cukup dijalankan sendiri. Jalankan `cmd/web`/`cmd/worker` sebagai proses layanan; konfigurasi `.env` backend dimuat relatif terhadap working directory proses.

Untuk deployment HTTPS, set `APP_ENV=production`, `SECURE_COOKIES=true` dan `FRONTEND_ORIGIN=https://<host-publik>` tanpa path. Arahkan trafik browser ke Next melalui reverse proxy HTTPS; `/api/*` diteruskan Next ke Go internal. Jika origin Go berubah, **build ulang Next**. Gunakan hostname publik konsisten agar cookie sesi/CSRF tetap tersedia setelah reload/deep link. `GO_API_ORIGIN` adalah konfigurasi server Next; kredensial/key tidak masuk `NEXT_PUBLIC_*`. Deployment HTTPS belum dibuktikan oleh audit lokal.

## Alur penggunaan

1. Admin membuat user, grup, membership dan leader dari halaman **Pengguna/Grup**. Leader harus anggota grup; siapkan pengganti sebelum menghapus membership leader.
2. Admin menambah koneksi dari **Koneksi**, lalu menguji koneksi dan memberi grant grup **View Only** atau **View + Edit**. Admin platform tidak otomatis mendapat akses target. Pengguna dengan beberapa grup memperoleh grant tertinggi.
3. Pilih database, jelajahi schema/tabel/kolom/constraint/index dan data read-only. Pagination viewer berisi maksimal 50 row per halaman. Schema diff dapat menyiapkan SQL draft; lengkapi down atau alasan irreversible.
4. Editor menyimpan migration berisi SQL up/down atau irreversible + alasan, catatan kompatibilitas, dan mode `NORMAL`/`BATCH`. Validasi bersifat statis; leader tetap perlu meninjau dampak pada aplikasi.
5. Ajukan review. **Setiap grup berakses**, termasuk View Only, perlu approval leader masing-masing. Pengaju tidak mendapat auto-approval; leader yang memimpin beberapa grup tetap memberi vote untuk tiap grup.
6. Pengaju memasukkan request yang sudah disetujui ke queue. API mengembalikan **202 + job ID**; worker menjalankan SQL. Halaman job memperbarui status/progress dan attempt; navigasi SPA tetap tersedia selama eksekusi.
7. History hanya memuat eksekusi committed. **Hide rollback** menyembunyikan pasangan execution asli dan rollback sukses berdasarkan execution ID. Attempt gagal tetap tersedia pada detail job. Rollback hanya untuk head reversible terakhir; forward menjalankan up asli melalui review/job baru.

SQL yang pernah masuk percobaan eksekusi terkunci. Perbaikan menggunakan migration baru. Perubahan policy/leader/grant atau revisi koneksi dapat membuat approval lama stale; ajukan review baru setelah masalahnya diselesaikan. Rename koneksi mempertahankan revision; rotasi password/username/SSL menaikkannya. Perubahan host/port/database ditolak ketika masih terikat request/job/gate yang dilindungi.

Mode batch mendukung template satu `UPDATE`, key integer unik/tetap, schema/tabel/key/scope dan batch size **1–10.000**. Scope dibekukan di target; setiap batch memiliki transaksi dan checkpoint atomik. Status `PARTIAL`, `PARTIALLY_REVERTED` atau `UNKNOWN` menahan migration berikutnya sampai pemulihan sah. Langkah recovery, contoh SQL, troubleshooting, dan batas yang masih terbuka ada pada [runbook runtime/demo](docs/milestone-2/runtime-and-demo.md).

## Route dan kontrak API

| SPA pada Next | Fungsi |
| --- | --- |
| `/login`, `/` | Login dan database yang dapat diakses |
| `/platform/users`, `/platform/groups`, `/platform/groups/{id}` | Administrasi user/grup/member/leader/grant |
| `/connections` | CRUD/test koneksi oleh admin |
| `/databases/{id}`, `/databases/{id}/schema-diff` | Viewer dan schema diff |
| `/databases/{id}/migrations`, `.../new`, `.../{migrationId}` | Draft, validasi dan pengajuan review |
| `/operation-requests/{id}`, `/jobs/{id}` | Approval, enqueue, progress/attempt/recovery |
| `/databases/{id}/history`, `/activity` | History committed serta daftar review/job |

API memakai prefix `/api/v1`, cookie session dan envelope `data`/`error`; ID dikirim sebagai string. `GET /api/v1/csrf` menyediakan `data.csrf_token`; mutation JSON mengirim header `X-CSRF-Token`. Login juga membutuhkan CSRF; logout sukses mengembalikan **204 tanpa body**.

| Endpoint API | Fungsi |
| --- | --- |
| `POST /auth/login`, `GET /auth/me`, `POST /auth/logout` | Autentikasi |
| `/users`, `/groups`, `/groups/{id}/...` | Administrasi platform |
| `/connections`, `/connections/{id}`, `POST /connections/{id}/test` | Koneksi; password write-only |
| `GET /databases`, `GET /databases/{id}/{schemas,tables,table,data,schema-diff}` | Target ber-grant dan viewer |
| `/databases/{id}/migrations`, `.../{migrationId}`, `POST .../{migrationId}/validate` | Definisi/revisi/validasi |
| `/databases/{id}/operation-requests`, `/operation-requests/{id}`, `POST .../{id}/approvals` | Review seluruh grup |
| `POST /operation-requests/{id}/enqueue` | Publish job dengan `Idempotency-Key` stabil |
| `GET /jobs/{id}`, `GET /jobs/{id}/attempts`, `GET /databases/{id}/jobs` | Job dan attempts; daftar default 25, limit 1–100 |
| `GET /databases/{id}/history?hide_rollback=true` | History default 50, limit 1–100; cursor opaque |

Gunakan `next_cursor` apa adanya; reset cursor ketika filter berubah. Salinan SQL hanya dibaca oleh actor dengan grant target. API tidak mengembalikan password, token lease, idempotency key atau trace carrier job. Sesi revoked/expired menghasilkan 401; akses target ditolak menghasilkan 403. Jalur HTML legacy tidak dipasang pada runtime M2.

## Konfigurasi backend

| Variabel | Default/ketentuan |
| --- | --- |
| `PLATFORM_DATABASE_URL` | Wajib; database metadata platform |
| `CSRF_AUTH_KEY`, `DATABASE_CREDENTIAL_KEY` | Wajib; masing-masing 64 karakter hex dan berbeda |
| `PORT`, `APP_ENV` | `8080`, `development`; env juga menerima `test`/`production` |
| `FRONTEND_ORIGIN` | Development tanpa override menerima localhost/127.0.0.1:3000; isi origin browser saat port/host berbeda |
| `SECURE_COOKIES` | `false`; wajib `true` di production |
| `INITIAL_ADMIN_USERNAME`, `INITIAL_ADMIN_PASSWORD` | Bootstrap opsional, isi berpasangan; password minimal 8 karakter |
| `WORKER_ID` | `<hostname>-<pid>` |
| `WORKER_CONCURRENCY`, `WORKER_POLL_INTERVAL` | `2`, `1s` |
| `JOB_LEASE_DURATION`, `JOB_HEARTBEAT_INTERVAL` | `30s`, `10s`; heartbeat harus lebih kecil dari lease |
| `JOB_MAX_RETRIES` | `3`; hanya kegagalan sementara yang layak retry |
| `TARGET_EXECUTION_TIMEOUT` | `10m` per attempt |

## Pengujian dan bukti

```bash
# Unit: DSN integration/alias dinonaktifkan secara eksplisit; skip DB di sini wajar.
make test-unit
go vet ./...
go build ./...

# Frontend + guard fixture: lint/format/typecheck/101 tes/build/4 tes Python.
make frontend-check
```

Integration memakai **cluster disposable**, terpisah dari database development dan fixture browser. `scripts/setup-test-dbs.sh`/`.ps1` melakukan terminate/drop/recreate database `platform_test`, `target_test`, `target_test_a`, `target_test_b`; baca script sebelum menjalankannya. Gunakan role/password SCRAM fixture dan DSN eksplisit seperti [backend CI](.github/workflows/backend-ci.yml):

```bash
# Setelah provisioning pada cluster test milik sendiri; ganti port/password fixture.
export PLATFORM_TEST_DATABASE_URL='postgres://platform_app:FIXTURE_PASSWORD@127.0.0.1:5432/platform_test?sslmode=disable'
export TEST_PLATFORM_DATABASE_URL="$PLATFORM_TEST_DATABASE_URL"
export TARGET_TEST_DATABASE_URL='postgres://platform_app:FIXTURE_PASSWORD@127.0.0.1:5432/target_test_a?sslmode=disable'
export TARGET_TEST_DATABASE_B_URL='postgres://platform_app:FIXTURE_PASSWORD@127.0.0.1:5432/target_test_b?sslmode=disable'
export BENCHMARK_DATABASE_URL='postgres://platform_app:FIXTURE_PASSWORD@127.0.0.1:5432/target_test?sslmode=disable'
export MIGRATION_READONLY_TEST_DATABASE_URL="$BENCHMARK_DATABASE_URL"
export TELEMETRY_TEST_DATABASE_URL="$PLATFORM_TEST_DATABASE_URL"
make test-integration
```

`MIGRATION_READONLY_TEST_DATABASE_URL` pada suite ini memakai role writable karena helper menyiapkan fixture dan role read-only sendiri. Jangan menjalankan tes paralel pada metadata target bersama; `test-integration` memakai `-p 1`. CI menolak skip tingkat atas; verifikasi jumlah fail/skip, bukan hanya exit code. Jika mengedit `.templ`, jalankan `make generate` dan sertakan hasil generator; tes biasa tidak memerlukan regenerasi.

Benchmark besar terpisah dari suite compact. `RUN_PERF_BENCHMARK=1` mengaktifkan dataset minimal 1 juta row, full-row UPDATE, batch maksimal 10.000, tiga baseline dan fail/resume. Gunakan URI target disposable tanpa password pada string (misalnya autentikasi melalui `PGPASSFILE`) karena wrapper benchmark masih memiliki backlog redaksi; lihat runbook. Pengujian worker pada benchmark memakai fixture approval/revalidator khusus, sehingga belum membuktikan seluruh workflow HTTP/SPA dengan dataset besar.

## Cutover M1

Hentikan penulis M1 dan siapkan backup target sebelum import. Terapkan schema platform, lalu preview:

```bash
go run ./cmd/migrate
go run ./cmd/import-m1 --database-id 12
# Setelah laporan ditinjau; actor harus platform admin.
go run ./cmd/import-m1 --database-id 12 --actor-id 1 --apply
```

Import default dry-run, idempotent dan tidak menjalankan ulang SQL M1. APPLIED menjadi baseline immutable dengan execution ID deterministik; DRAFT/FAILED menjadi draft dengan provenance. Tabel M1 dipertahankan. Inisialisasi telemetry importer masih perlu diintegrasikan dari branch owner; jangan menganggap semua CLI sudah memiliki konfigurasi logging/tracing yang sama.

## Struktur dan kontributor

Source utama: `internal/{api,auth,platform,database,definition,approval,jobs,execution,legacy,telemetry,web}`, `cmd/`, `db/migrations/`, `frontend/`, `observability/`, `scripts/`. Template `internal/{ui,platformui,migration}` dan CSS `web/static/` dipertahankan untuk kompatibilitas.

| Kontributor | NIM |
| --- | --- |
| Kevin Wirya Valerian | 13524019 |
| Emilio Justin | 13524043 |
| Muhammad Aufar Rizqi Kusuma | 13524061 |
