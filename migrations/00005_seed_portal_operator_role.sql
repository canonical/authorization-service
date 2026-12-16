--  Copyright 2026 Canonical Ltd.
--  SPDX-License-Identifier: AGPL-3.0-only

-- +goose Up
-- +goose StatementBegin

-- Global (tenant='') Portal operator role. The id is fixed so every deployment
-- refers to the same role:<id> object (see authz/model/core/core.fga).
INSERT INTO roles (id, tenant, name, description)
VALUES ('01a27de5-7708-72e1-944a-ba944cc0ac2e', '', 'operator', 'Portal operator')
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DELETE FROM roles WHERE id = '01a27de5-7708-72e1-944a-ba944cc0ac2e';

-- +goose StatementEnd
