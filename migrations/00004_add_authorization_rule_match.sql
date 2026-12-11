--  Copyright 2026 Canonical Ltd.
--  SPDX-License-Identifier: AGPL-3.0-only

-- +goose Up
-- +goose StatementBegin
ALTER TABLE authorization_rule
    ADD COLUMN match TEXT NOT NULL DEFAULT '';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE authorization_rule
    DROP COLUMN IF EXISTS match;
-- +goose StatementEnd
