--  Copyright 2026 Canonical Ltd.
--  SPDX-License-Identifier: AGPL-3.0-only

-- +goose Up
-- +goose StatementBegin

-- Global (tenant='') Portal operator role. The id is fixed so every deployment
-- refers to the same role:<id> object (see authz/model/core/core.fga).
INSERT INTO roles (id, tenant, name, description)
VALUES ('01a27de5-7708-72e1-944a-ba944cc0ac2e', '', 'operator', 'Portal operator')
ON CONFLICT (id) DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Refuse while the role still has assignments or grants
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM user_roles WHERE role_id = '01a27de5-7708-72e1-944a-ba944cc0ac2e')
        OR EXISTS (SELECT 1 FROM group_roles WHERE role_id = '01a27de5-7708-72e1-944a-ba944cc0ac2e')
        OR EXISTS (
            SELECT 1 FROM authorization_tuples
            WHERE object = 'role:01a27de5-7708-72e1-944a-ba944cc0ac2e'
                OR subject = 'role:01a27de5-7708-72e1-944a-ba944cc0ac2e'
                OR subject LIKE 'role:01a27de5-7708-72e1-944a-ba944cc0ac2e#%'
        ) THEN
        RAISE EXCEPTION 'operator role 01a27de5-7708-72e1-944a-ba944cc0ac2e still has assignments or grants; delete it via the management API and wait for cleanup before rolling back';
    END IF;

    DELETE FROM roles WHERE id = '01a27de5-7708-72e1-944a-ba944cc0ac2e';
END $$;

-- +goose StatementEnd
