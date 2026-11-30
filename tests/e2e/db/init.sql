DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'appuser') THEN
        CREATE ROLE appuser LOGIN PASSWORD 'AppSecret123!';
    END IF;
END
$$;

SELECT 'CREATE DATABASE appdb OWNER appuser'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'appdb')\gexec

\connect appdb

CREATE TABLE IF NOT EXISTS health_check (
    id SERIAL PRIMARY KEY,
    service_name TEXT NOT NULL,
    status TEXT NOT NULL,
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

GRANT ALL PRIVILEGES ON DATABASE appdb TO appuser;
GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO appuser;
GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public TO appuser;

INSERT INTO health_check (service_name, status)
SELECT 'apis-e2e-db', 'ready'
WHERE NOT EXISTS (SELECT 1 FROM health_check WHERE service_name = 'apis-e2e-db');
