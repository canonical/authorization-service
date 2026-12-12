--  Copyright 2026 Canonical Ltd.
--  SPDX-License-Identifier: AGPL-3.0-only

-- +goose Up
-- +goose StatementBegin

-- Tenant-scoped roles managed by the ReBAC management API. Roles are soft-deleted
-- via deleted_at so reads exclude them immediately while asynchronous cleanup runs.
CREATE TABLE roles (
    seq_id      BIGINT      GENERATED ALWAYS AS IDENTITY,
    id          UUID        PRIMARY KEY,
    tenant      TEXT        NOT NULL DEFAULT '',
    name        TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at  TIMESTAMPTZ
);

-- One active role name per tenant.
CREATE UNIQUE INDEX uq_roles_tenant_name_active
    ON roles (tenant, name)
    WHERE deleted_at IS NULL;

-- Keyset cursor scans over active roles per tenant.
CREATE INDEX idx_roles_tenant_seq
    ON roles (tenant, seq_id)
    WHERE deleted_at IS NULL;

-- Persisted user-to-role assignments (user -> role soft link). user -> group
-- membership stays ephemeral in STS tokens and is never stored here.
CREATE TABLE user_roles (
    seq_id     BIGINT      GENERATED ALWAYS AS IDENTITY,
    user_id    TEXT        NOT NULL,
    role_id    UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, role_id)
);

CREATE INDEX idx_user_roles_user_seq
    ON user_roles (user_id, seq_id);

CREATE INDEX idx_user_roles_role_seq
    ON user_roles (role_id, seq_id);

-- Persisted group-to-role assignments (group -> role soft link).
CREATE TABLE group_roles (
    seq_id     BIGINT      GENERATED ALWAYS AS IDENTITY,
    group_id   TEXT        NOT NULL,
    role_id    UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (group_id, role_id)
);

CREATE INDEX idx_group_roles_group_seq
    ON group_roles (group_id, seq_id);

CREATE INDEX idx_group_roles_role_seq
    ON group_roles (role_id, seq_id);

-- Monotonic cursor, tenant scope, and decomposed subject/object columns on the
-- tuple projection for direct-only keyset queries.
ALTER TABLE authorization_tuples
    ADD COLUMN seq_id       BIGINT GENERATED ALWAYS AS IDENTITY,
    ADD COLUMN tenant       TEXT   NOT NULL DEFAULT '',
    ADD COLUMN subject_type TEXT   GENERATED ALWAYS AS (split_part(subject, ':', 1)) STORED,
    ADD COLUMN subject_id   TEXT   GENERATED ALWAYS AS (substr(subject, strpos(subject, ':') + 1)) STORED,
    ADD COLUMN object_type  TEXT   GENERATED ALWAYS AS (split_part(object, ':', 1)) STORED,
    ADD COLUMN object_id    TEXT   GENERATED ALWAYS AS (substr(object, strpos(object, ':') + 1)) STORED,
    ADD CONSTRAINT chk_authorization_tuples_colon_delimited
        CHECK (strpos(subject, ':') > 1 AND strpos(object, ':') > 1);

-- Request fingerprint for management idempotency replay.
ALTER TABLE permission_update_work
    ADD COLUMN request_hash TEXT;

-- Replaced by decomposed-column keyset indexes below.
DROP INDEX IF EXISTS idx_authorization_tuples_subject_userset;

CREATE INDEX idx_authz_tuples_subject_seq
    ON authorization_tuples (tenant, subject_type, subject_id, user_set_subject_relation, seq_id)
    INCLUDE (object_type, object_id, relation);

CREATE INDEX idx_authz_tuples_subject_type_seq
    ON authorization_tuples (tenant, subject_type, subject_id, user_set_subject_relation, object_type, seq_id)
    INCLUDE (relation, object_id);

CREATE INDEX idx_authz_tuples_object_seq
    ON authorization_tuples (tenant, object_type, object_id, relation, seq_id);

CREATE INDEX idx_authz_tuples_subject_natural
    ON authorization_tuples (subject_type, subject_id, user_set_subject_relation, seq_id)
    INCLUDE (tenant, relation, object_type, object_id, object, created_at);

CREATE INDEX idx_authz_tuples_object_natural
    ON authorization_tuples (object_type, object_id, seq_id)
    INCLUDE (tenant, subject_type, subject_id, user_set_subject_relation, relation, created_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_authz_tuples_object_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_type_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_seq;
DROP INDEX IF EXISTS idx_authz_tuples_object_natural;
DROP INDEX IF EXISTS idx_authz_tuples_subject_natural;

ALTER TABLE permission_update_work
    DROP COLUMN IF EXISTS request_hash;

CREATE INDEX idx_authorization_tuples_subject_userset
    ON authorization_tuples (subject, user_set_subject_relation);

ALTER TABLE authorization_tuples
    DROP CONSTRAINT IF EXISTS chk_authorization_tuples_colon_delimited,
    DROP COLUMN IF EXISTS object_id,
    DROP COLUMN IF EXISTS object_type,
    DROP COLUMN IF EXISTS subject_id,
    DROP COLUMN IF EXISTS subject_type,
    DROP COLUMN IF EXISTS tenant,
    DROP COLUMN IF EXISTS seq_id;

DROP TABLE IF EXISTS group_roles;
DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS roles;

-- +goose StatementEnd
