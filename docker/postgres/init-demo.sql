-- Automatic initialization script for Teras Data local Docker Compose demo.
-- Executed once when the postgres volume is initialized.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'platform_app') THEN
    CREATE ROLE platform_app LOGIN PASSWORD 'demo_app_password_2026';
  ELSE
    ALTER ROLE platform_app WITH LOGIN PASSWORD 'demo_app_password_2026';
  END IF;

  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'platform_readonly') THEN
    CREATE ROLE platform_readonly LOGIN PASSWORD 'demo_ro_password_2026';
  ELSE
    ALTER ROLE platform_readonly WITH LOGIN PASSWORD 'demo_ro_password_2026';
  END IF;
END $$;

-- 1. Primary platform metadata database and custom demo target databases
CREATE DATABASE platform_demo OWNER platform_app;
CREATE DATABASE target_demo_a OWNER platform_app;
CREATE DATABASE target_demo_b OWNER platform_app;
CREATE DATABASE target_demo_m1 OWNER platform_app;

-- 2. Optional disposable F10 fixture databases (for automated demo seeding)
CREATE DATABASE f10_target_test OWNER platform_app;
CREATE DATABASE f10_failure_test OWNER platform_app;
CREATE DATABASE f10_unused_test OWNER platform_app;
CREATE DATABASE f10_resume_test OWNER platform_app;
CREATE DATABASE f10_compensate_test OWNER platform_app;
CREATE DATABASE f10_corrective_test OWNER platform_app;
CREATE DATABASE f10_forward_test OWNER platform_app;

-- ============================================================================
-- Custom Sample Database 1: target_demo_a ("Toko Online DB")
-- Includes >50 rows for pagination demo, NULL/empty edge cases,
-- multiple schemas ("inventory", "staging_ref") for Schema Diff demo.
-- ============================================================================
\connect target_demo_a
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;
ALTER DEFAULT PRIVILEGES FOR ROLE platform_app IN SCHEMA public GRANT SELECT ON TABLES TO platform_readonly;

CREATE SCHEMA IF NOT EXISTS inventory AUTHORIZATION platform_app;
CREATE SCHEMA IF NOT EXISTS staging_ref AUTHORIZATION platform_app;
GRANT USAGE ON SCHEMA inventory, staging_ref TO platform_readonly;

CREATE TABLE public.customers (
  id SERIAL PRIMARY KEY,
  full_name TEXT NOT NULL,
  email TEXT NOT NULL UNIQUE,
  tier TEXT NOT NULL DEFAULT 'REGULAR',
  notes TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO public.customers (full_name, email, tier, notes) VALUES
  ('Andi Pratama', 'andi.pratama@example.test', 'GOLD', 'Pelanggan prioritas'),
  ('Budi Santoso', 'budi.santoso@example.test', 'REGULAR', NULL),
  ('Citra Lestari', 'citra.lestari@example.test', 'PLATINUM', ''),
  ('Dewi Anggraini', 'dewi.anggraini@example.test', 'REGULAR', 'Catatan pengiriman siang'),
  ('Eko Wijaya', 'eko.wijaya@example.test', 'GOLD', NULL),
  ('Fajar Nugroho', 'fajar.nugroho@example.test', 'REGULAR', 'Verifikasi alamat selesai'),
  ('Gita Permata', 'gita.permata@example.test', 'PLATINUM', 'VIP corporate account'),
  ('Hendra Kusuma', 'hendra.kusuma@example.test', 'REGULAR', '');

CREATE TABLE public.products (
  id BIGINT PRIMARY KEY,
  sku TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  category TEXT NOT NULL,
  price_idr INTEGER NOT NULL,
  stock INTEGER NOT NULL DEFAULT 0,
  is_active BOOLEAN NOT NULL DEFAULT true
);

INSERT INTO public.products (id, sku, name, category, price_idr, stock, is_active)
SELECT
  g,
  'SKU-' || lpad(g::text, 4, '0'),
  'Produk Katalog #' || g,
  CASE (g % 4)
    WHEN 0 THEN 'Elektronik'
    WHEN 1 THEN 'Aksesoris'
    WHEN 2 THEN 'Kantor'
    ELSE 'Rumah Tangga'
  END,
  25000 + (g * 5000),
  (g * 3) % 120,
  (g % 7 <> 0)
FROM generate_series(1, 65) AS g;

CREATE TABLE inventory.warehouses (
  id SERIAL PRIMARY KEY,
  code TEXT NOT NULL UNIQUE,
  city TEXT NOT NULL,
  capacity INTEGER NOT NULL
);

INSERT INTO inventory.warehouses (code, city, capacity) VALUES
  ('WH-BDG-01', 'Bandung', 5000),
  ('WH-JKT-01', 'Jakarta', 12000),
  ('WH-SBY-01', 'Surabaya', 8000),
  ('WH-YGY-01', 'Yogyakarta', 3500);

-- Reference schema table for Schema Diff testing (staging_ref vs public)
CREATE TABLE staging_ref.products (
  id BIGINT PRIMARY KEY,
  sku TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  category TEXT NOT NULL,
  price_idr INTEGER NOT NULL,
  discount_percent NUMERIC(5,2) NOT NULL DEFAULT 0,
  warehouse_code TEXT
);

ALTER TABLE public.customers OWNER TO platform_app;
ALTER TABLE public.products OWNER TO platform_app;
ALTER TABLE inventory.warehouses OWNER TO platform_app;
ALTER TABLE staging_ref.products OWNER TO platform_app;
GRANT SELECT ON ALL TABLES IN SCHEMA public, inventory, staging_ref TO platform_readonly;

-- ============================================================================
-- Custom Sample Database 2: target_demo_b ("Analytics Events DB")
-- Separate database for testing parallel multi-target execution.
-- ============================================================================
\connect target_demo_b
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;
ALTER DEFAULT PRIVILEGES FOR ROLE platform_app IN SCHEMA public GRANT SELECT ON TABLES TO platform_readonly;

CREATE SCHEMA IF NOT EXISTS reporting AUTHORIZATION platform_app;
GRANT USAGE ON SCHEMA reporting TO platform_readonly;

CREATE TABLE public.events (
  id BIGSERIAL PRIMARY KEY,
  event_type TEXT NOT NULL,
  actor TEXT NOT NULL,
  payload JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO public.events (event_type, actor, payload)
SELECT
  CASE (g % 3)
    WHEN 0 THEN 'page.view'
    WHEN 1 THEN 'order.created'
    ELSE 'payment.settled'
  END,
  'user-' || ((g % 5) + 1),
  jsonb_build_object('seq', g, 'source', 'web-demo', 'ok', true)
FROM generate_series(1, 15) AS g;

CREATE TABLE reporting.daily_summary (
  summary_date DATE PRIMARY KEY,
  total_events INTEGER NOT NULL,
  unique_actors INTEGER NOT NULL
);

INSERT INTO reporting.daily_summary (summary_date, total_events, unique_actors) VALUES
  ('2026-11-17', 1240, 310),
  ('2026-11-18', 1485, 355),
  ('2026-11-19', 1390, 342),
  ('2026-11-20', 1760, 412),
  ('2026-11-21', 1620, 389),
  ('2026-11-22', 1845, 430);

ALTER TABLE public.events OWNER TO platform_app;
ALTER TABLE reporting.daily_summary OWNER TO platform_app;
GRANT SELECT ON ALL TABLES IN SCHEMA public, reporting TO platform_readonly;

-- ============================================================================
-- Disposable F10 fixture databases
-- ============================================================================
\connect f10_target_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

\connect f10_failure_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

\connect f10_unused_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

\connect f10_resume_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

\connect f10_compensate_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

\connect f10_corrective_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

\connect f10_forward_test
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;

-- ============================================================================
-- Custom Sample Database 3: target_demo_m1 ("Legacy M1 Store")
-- Pre-seeded with Milestone 1 legacy migration_history for cmd/import-m1 demo.
-- ============================================================================
\connect target_demo_m1
GRANT ALL ON SCHEMA public TO platform_app;
GRANT USAGE ON SCHEMA public TO platform_readonly;
CREATE SCHEMA IF NOT EXISTS if3110_platform AUTHORIZATION platform_app;

CREATE TABLE if3110_platform.migration_history (
  id BIGSERIAL PRIMARY KEY,
  version BIGINT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  sql_text TEXT NOT NULL,
  status TEXT NOT NULL,
  created_by TEXT NOT NULL DEFAULT '',
  executed_by TEXT NOT NULL DEFAULT '',
  error_message TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  executed_at TIMESTAMPTZ
);

CREATE TABLE public.m1_legacy_users (
  id SERIAL PRIMARY KEY,
  username TEXT NOT NULL
);
INSERT INTO public.m1_legacy_users (username) VALUES ('existing_user_1'), ('existing_user_2');

INSERT INTO if3110_platform.migration_history
  (version, title, sql_text, status, created_by, executed_by, error_message, created_at, updated_at, executed_at)
VALUES
  (1, 'm1_create_users', 'CREATE TABLE public.m1_legacy_users (id SERIAL PRIMARY KEY, username TEXT NOT NULL); INSERT INTO public.m1_legacy_users (username) VALUES (''JANGAN_DIEKSEKUSI_ULANG'');', 'APPLIED', 'm1-author', 'm1-admin', '', '2026-10-01T09:00:00Z', '2026-10-01T09:00:05Z', '2026-10-01T09:00:05Z'),
  (2, 'm1_failed_index', 'CREATE INDEX idx_missing ON public.tabel_salah(id);', 'FAILED', 'm1-author', 'm1-admin', 'ERROR: relation "public.tabel_salah" does not exist (SQLSTATE 42P01)', '2026-10-02T10:00:00Z', '2026-10-02T10:00:02Z', '2026-10-02T10:00:02Z'),
  (3, 'm1_draft_column', 'ALTER TABLE public.m1_legacy_users ADD COLUMN bio TEXT;', 'DRAFT', 'm1-author', '', '', '2026-10-03T11:00:00Z', '2026-10-03T11:00:00Z', NULL);

ALTER TABLE if3110_platform.migration_history OWNER TO platform_app;
ALTER TABLE public.m1_legacy_users OWNER TO platform_app;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO platform_readonly;
