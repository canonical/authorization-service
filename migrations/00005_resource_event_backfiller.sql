--  Copyright 2026 Canonical Ltd.
--  SPDX-License-Identifier: AGPL-3.0-only

-- +goose Up
-- +goose StatementBegin
CREATE TABLE role_types (
    id          UUID        PRIMARY KEY,
    slug        TEXT        NOT NULL UNIQUE,
    service_id  UUID        REFERENCES federated_service (id) ON DELETE CASCADE,
    description TEXT        NOT NULL DEFAULT '',
    is_builtin  BOOLEAN     NOT NULL DEFAULT false,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO role_types (id, slug, service_id, description, is_builtin) VALUES
    ('00000000-0000-7000-8000-000000000001', 'admin',  NULL, 'Full administrative access across tenant resources', true),
    ('00000000-0000-7000-8000-000000000002', 'editor', NULL, 'Read and modify access across tenant resources', true),
    ('00000000-0000-7000-8000-000000000003', 'viewer', NULL, 'Read-only access across tenant resources', true);

ALTER TABLE roles
    ADD COLUMN is_system BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE role_role_types (
    role_id      UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    role_type_id UUID        NOT NULL REFERENCES role_types (id) ON DELETE RESTRICT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (role_id, role_type_id)
);

CREATE INDEX idx_role_role_types_type_id
    ON role_role_types (role_type_id, role_id);

CREATE TABLE role_type_mappings (
    id                   UUID        PRIMARY KEY,
    service_id           UUID        NOT NULL REFERENCES federated_service (id) ON DELETE CASCADE,
    revision             TEXT        NOT NULL,
    object_resource_type TEXT        NOT NULL,
    role_type_id         UUID        NOT NULL REFERENCES role_types (id) ON DELETE RESTRICT,
    relation             TEXT        NOT NULL,
    CONSTRAINT uq_role_type_mappings_owner_rule UNIQUE (object_resource_type, role_type_id, relation)
);

CREATE INDEX idx_role_type_mappings_service_type
    ON role_type_mappings (service_id, object_resource_type);

CREATE TABLE authorization_resources (
    seq_id      BIGINT      GENERATED ALWAYS AS IDENTITY,
    tenant      TEXT        NOT NULL DEFAULT '',
    service     TEXT        NOT NULL,
    object_type TEXT        NOT NULL,
    object_id   TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (service, object_type, object_id, tenant)
);

CREATE INDEX idx_authorization_resources_service_seq
    ON authorization_resources (service, tenant, seq_id);

CREATE INDEX idx_authorization_resources_service_only_seq
    ON authorization_resources (service, seq_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_authorization_resources_service_only_seq;
DROP INDEX IF EXISTS idx_authorization_resources_service_seq;
DROP TABLE IF EXISTS authorization_resources;

DROP INDEX IF EXISTS idx_role_type_mappings_service_type;
DROP TABLE IF EXISTS role_type_mappings;

DROP INDEX IF EXISTS idx_role_role_types_type_id;
DROP TABLE IF EXISTS role_role_types;

ALTER TABLE roles
    DROP COLUMN IF EXISTS is_system;

DROP TABLE IF EXISTS role_types;
-- +goose StatementEnd
