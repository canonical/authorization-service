// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v5"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/authorization-service/api/v1"

	"github.com/canonical/authorization-service/internal/model/permissions"
	repomocks "github.com/canonical/authorization-service/internal/repository/mocks"
)

func setupWorkMocks(t *testing.T) (*repomocks.MockDBClientInterface, pgxmock.PgxPoolIface) {
	t.Helper()
	ctrl := gomock.NewController(t)
	mockDB := repomocks.NewMockDBClientInterface(ctrl)
	pool, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("failed to create pgxmock pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	mockDB.EXPECT().Builder().Return(sq.StatementBuilder.PlaceholderFormat(sq.Dollar)).AnyTimes()
	return mockDB, pool
}

func strPtr(s string) *string {
	return &s
}

func sampleRow() permissions.WorkRow {
	return permissions.WorkRow{
		Service:        "payments",
		MessageID:      "msg-1",
		IdempotencyKey: "idem-1",
		Version:        "1",
		IngestionTime:  time.Unix(0, 0).UTC(),
		Payload:        []byte{0x01},
	}
}

func TestPermissionWork_Insert_Success(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	mockDB.EXPECT().
		Exec(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectExec(".*").WillReturnResult(pgxmock.NewResult("INSERT", 1))
			return pool.Exec(ctx, "test")
		})

	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)
	if err := repo.Insert(context.Background(), sampleRow()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertObserveQuery(t, metrics, "insert", false)
}

func TestPermissionWork_Insert_Duplicate(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	mockDB.EXPECT().
		Exec(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectExec(".*").WillReturnError(&pgconn.PgError{Code: pgUniqueViolation})
			return pool.Exec(ctx, "test")
		})

	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)
	err := repo.Insert(context.Background(), sampleRow())
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("expected ErrDuplicate, got %v", err)
	}
	// ErrDuplicate is still passed to ObserveQuery as a non-nil error: the
	// repository layer has no way to distinguish an idempotent duplicate from a
	// genuine failure, so the "error" result here is expected, not a bug.
	assertObserveQuery(t, metrics, "insert", true)
}

func TestPermissionWork_Insert_OtherError(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	mockDB.EXPECT().
		Exec(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectExec(".*").WillReturnError(errors.New("connection refused"))
			return pool.Exec(ctx, "test")
		})

	repo := NewPostgresPermissionWorkRepository(mockDB, nil)
	err := repo.Insert(context.Background(), sampleRow())
	if err == nil || errors.Is(err, ErrDuplicate) {
		t.Fatalf("expected non-duplicate error, got %v", err)
	}
}

func TestPermissionWork_ClaimBatch_Success(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	// The claim runs SELECT ... FOR UPDATE SKIP LOCKED then UPDATE ... in one tx.
	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery(".*").
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnRows(
					pgxmock.NewRows([]string{"id", "service", "message_id", "payload", "event_time", "attempt_count", "correlation_id"}).
						AddRow("row-1", "payments", "msg-1", []byte{0x01}, (*time.Time)(nil), 0, (*string)(nil)).
						AddRow("row-2", "payments", "msg-2", []byte{0x02}, (*time.Time)(nil), 2, strPtr("corr-2")),
				)
			pool.ExpectExec(".*").
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnResult(pgxmock.NewResult("UPDATE", 2))
			pool.ExpectCommit()
			return pool.Begin(ctx)
		})

	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)
	rows, err := repo.ClaimBatch(context.Background(), 20, 5*time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 claimed rows, got %d", len(rows))
	}
	if rows[0].ID != "row-1" || rows[1].AttemptCount != 2 {
		t.Fatalf("unexpected claimed rows: %+v", rows)
	}
	assertObserveQuery(t, metrics, "claim_batch", false)
}

func TestPermissionWork_ClaimBatch_Empty(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	// No eligible rows: the claim commits without issuing the UPDATE.
	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery(".*").
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnRows(
					pgxmock.NewRows([]string{"id", "service", "message_id", "payload", "event_time", "attempt_count", "correlation_id"}),
				)
			pool.ExpectRollback()
			return pool.Begin(ctx)
		})

	repo := NewPostgresPermissionWorkRepository(mockDB, nil)
	rows, err := repo.ClaimBatch(context.Background(), 20, 5*time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected no claimed rows, got %d", len(rows))
	}
}

func TestPermissionWork_RecordProcessed_Success(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)
	payload, err := proto.Marshal(&messagesv1.PermissionUpdateEnvelope{
		Version: "1",
		Service: "payments",
		Tenant:  new("300"),
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			// Tenant payload lookup for bookkeeping scoping.
			pool.ExpectQuery("SELECT payload FROM permission_update_work").
				WithArgs("row-1").
				WillReturnRows(pgxmock.NewRows([]string{"payload"}).AddRow(payload))
			// Direct subject write (7 args including id and tenant "300")
			pool.ExpectExec("INSERT INTO authorization_tuples").
				WithArgs(pgxmock.AnyArg(), "payments", "user:u1", (*string)(nil), "viewer", "doc:d1", "300").
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			// Userset subject write (7 args including id and tenant "300")
			pool.ExpectExec("INSERT INTO authorization_tuples").
				WithArgs(pgxmock.AnyArg(), "payments", "role:admin", new("assignee"), "reader", "doc:d3", "300").
				WillReturnResult(pgxmock.NewResult("INSERT", 1))

			// Direct subject delete (tenant is no longer part of the predicate).
			pool.ExpectExec("DELETE FROM authorization_tuples").
				WithArgs("doc:d2", "editor", "user:u2").
				WillReturnResult(pgxmock.NewResult("DELETE", 1))
			// Userset subject delete.
			pool.ExpectExec("DELETE FROM authorization_tuples").
				WithArgs("doc:d4", "editor", "role:member", "assignee").
				WillReturnResult(pgxmock.NewResult("DELETE", 1))

			pool.ExpectExec("UPDATE permission_update_work").
				WithArgs("processed", nil, nil, "row-1").
				WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			pool.ExpectCommit()
			return pool.Begin(ctx)
		})

	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)
	err = repo.RecordProcessed(context.Background(), "row-1", "payments",
		[]permissions.Tuple{
			{Subject: "user:u1", Relation: "viewer", Object: "doc:d1"},
			{Subject: "role:admin#assignee", Relation: "reader", Object: "doc:d3"},
		},
		[]permissions.Tuple{
			{Subject: "user:u2", Relation: "editor", Object: "doc:d2"},
			{Subject: "role:member#assignee", Relation: "editor", Object: "doc:d4"},
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertObserveQuery(t, metrics, "record_processed", false)
}

func TestPermissionWork_MarkFailed(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	mockDB.EXPECT().
		Exec(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectExec(".*").WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			return pool.Exec(ctx, "test")
		})

	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)
	if err := repo.MarkFailed(context.Background(), "row-1", "openfga_write_rejected", "bad input"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertObserveQuery(t, metrics, "mark_failed", false)
}

func TestPermissionWork_MarkRetry(t *testing.T) {
	tests := []struct {
		name       string
		incAttempt bool
	}{
		{"pre-write failure increments attempts", true},
		{"post-write bookkeeping failure does not", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockDB, pool := setupWorkMocks(t)

			mockDB.EXPECT().
				Exec(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
					pool.ExpectExec(".*").WillReturnResult(pgxmock.NewResult("UPDATE", 1))
					return pool.Exec(ctx, "test")
				})

			repo := NewPostgresPermissionWorkRepository(mockDB, nil)
			if err := repo.MarkRetry(context.Background(), "row-1", "code", "msg", tc.incAttempt); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestPermissionWork_ReclaimStale(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery("SELECT pg_try_advisory_xact_lock.*").
				WithArgs(118871).
				WillReturnRows(pgxmock.NewRows([]string{"acquired"}).AddRow(true))
			pool.ExpectExec("UPDATE permission_update_work.*").
				WithArgs(string(permissions.StatusReceived), string(permissions.StatusProcessing), pgxmock.AnyArg()).
				WillReturnResult(pgxmock.NewResult("UPDATE", 3))
			pool.ExpectCommit()
			return pool.Begin(ctx)
		})

	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)
	n, err := repo.ReclaimStale(context.Background(), 15*time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 reclaimed rows, got %d", n)
	}
	assertObserveQuery(t, metrics, "reclaim_stale", false)
}

func TestPermissionWork_RecordProcessed_PayloadReadFailure(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery("SELECT payload FROM permission_update_work").
				WithArgs("row-1").
				WillReturnError(errors.New("db down"))
			pool.ExpectRollback()
			return pool.Begin(ctx)
		})

	repo := NewPostgresPermissionWorkRepository(mockDB, nil)
	err := repo.RecordProcessed(context.Background(), "row-1", "payments", nil, nil)
	if err == nil {
		t.Fatal("expected payload read failure to abort bookkeeping")
	}
}
func TestPermissionWork_GetIDByIdempotencyKey_RequestHash(t *testing.T) {
	t.Run("returns ID and request hash", func(t *testing.T) {
		mockDB, pool := setupWorkMocks(t)
		wantHash := "abc123"
		mockDB.EXPECT().
			QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
				pool.ExpectQuery("SELECT id, request_hash FROM permission_update_work").
					WithArgs("k1", "authorization-service").
					WillReturnRows(pgxmock.NewRows([]string{"id", "request_hash"}).AddRow("op-1", &wantHash))
				return pool.QueryRow(ctx, query, args...)
			})

		repo := NewPostgresPermissionWorkRepository(mockDB, nil)
		id, hash, err := repo.GetIDByIdempotencyKey(context.Background(), "authorization-service", "k1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if id != "op-1" || hash == nil || *hash != wantHash {
			t.Fatalf("got (%q, %v), want (%q, %q)", id, hash, "op-1", wantHash)
		}
	})

	t.Run("returns nil hash for listener row", func(t *testing.T) {
		mockDB, pool := setupWorkMocks(t)
		mockDB.EXPECT().
			QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
				pool.ExpectQuery("SELECT id, request_hash FROM permission_update_work").
					WithArgs("k2", "payments").
					WillReturnRows(pgxmock.NewRows([]string{"id", "request_hash"}).AddRow("op-2", (*string)(nil)))
				return pool.QueryRow(ctx, query, args...)
			})

		repo := NewPostgresPermissionWorkRepository(mockDB, nil)
		id, hash, err := repo.GetIDByIdempotencyKey(context.Background(), "payments", "k2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if id != "op-2" || hash != nil {
			t.Fatalf("got (%q, %v), want (%q, nil)", id, hash, "op-2")
		}
	})
}

func TestPermissionWork_RecordProcessed_LateWriteForDeletedRoleEnqueuesCleanup(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	mockDB, pool := setupWorkMocks(t)
	payload, err := proto.Marshal(&messagesv1.PermissionUpdateEnvelope{Tenant: new("acme")})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	deletedAt := time.Now().UTC()

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery("SELECT payload FROM permission_update_work").
				WithArgs("row-late").
				WillReturnRows(pgxmock.NewRows([]string{"payload"}).AddRow(payload))
			pool.ExpectQuery("SELECT tenant, deleted_at FROM roles WHERE id = \\$1 FOR UPDATE").
				WithArgs(roleID).
				WillReturnRows(pgxmock.NewRows([]string{"tenant", "deleted_at"}).AddRow("acme", &deletedAt))
			// Enqueue compensating cleanup row inside the same transaction (12 columns).
			pool.ExpectExec("INSERT INTO permission_update_work").
				WithArgs(
					pgxmock.AnyArg(), "authorization-service", pgxmock.AnyArg(), pgxmock.AnyArg(),
					"1", pgxmock.AnyArg(), pgxmock.AnyArg(), (*string)(nil),
					pgxmock.AnyArg(), (*string)(nil), -1, int64(-1),
				).
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			pool.ExpectExec("INSERT INTO authorization_tuples").
				WithArgs(pgxmock.AnyArg(), "authorization-service", "user:u1", (*string)(nil), "assignee", "role:"+roleID, "acme").
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			// Role-link insert must filter deleted_at IS NULL.
			pool.ExpectExec("INSERT INTO user_roles.*deleted_at IS NULL").
				WithArgs("u1", roleID).
				WillReturnResult(pgxmock.NewResult("INSERT", 0))
			pool.ExpectExec("UPDATE permission_update_work").
				WithArgs("processed", nil, nil, "row-late").
				WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			pool.ExpectCommit()
			return pool.Begin(ctx)
		})

	repo := NewPostgresPermissionWorkRepository(mockDB, nil)
	err = repo.RecordProcessed(context.Background(), "row-late", "authorization-service",
		[]permissions.Tuple{{Subject: "user:u1", Relation: "assignee", Object: "role:" + roleID}},
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := pool.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestPermissionWork_ServiceOwnsBackfillType(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)
	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)

	mockDB.EXPECT().
		QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
			pool.ExpectQuery("FROM role_type_mappings rtm").
				WithArgs("svc-x", "svc-x/contract").
				WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))
			return pool.QueryRow(ctx, query, args...)
		})

	owns, err := repo.ServiceOwnsBackfillType(context.Background(), "svc-x", "svc-x/contract")
	if err != nil || !owns {
		t.Fatalf("ServiceOwnsBackfillType() = (%v, %v), want (true, nil)", owns, err)
	}
	assertObserveQuery(t, metrics, "service_owns_backfill_type", false)
}

func TestPermissionWork_ServiceOwnsResource(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)
	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)

	mockDB.EXPECT().
		QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
			pool.ExpectQuery("FROM authorization_resources").
				WithArgs("300", "svc-x", "svc-x/contract", "1").
				WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))
			return pool.QueryRow(ctx, query, args...)
		})

	owns, err := repo.ServiceOwnsResource(context.Background(), "300", "svc-x", "svc-x/contract", "1")
	if err != nil || !owns {
		t.Fatalf("ServiceOwnsResource() = (%v, %v), want (true, nil)", owns, err)
	}
	assertObserveQuery(t, metrics, "service_owns_resource", false)
}

func TestPermissionWork_ListBackfillGrants(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)
	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)

	rows := pgxmock.NewRows([]string{"id", "relation"}).
		AddRow("role-1", "can_delete").
		AddRow("role-2", "can_edit")

	mockDB.EXPECT().
		Query(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectQuery("FROM roles r").
				WithArgs("svc-x", "svc-x/contract", "300").
				WillReturnRows(rows)
			return pool.Query(ctx, query, args...)
		})

	grants, err := repo.ListBackfillGrants(context.Background(), "svc-x", "svc-x/contract", "300")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(grants) != 2 || grants[0].RoleID != "role-1" || grants[0].Relation != "can_delete" {
		t.Fatalf("unexpected grants: %+v", grants)
	}
	assertObserveQuery(t, metrics, "list_backfill_grants", false)
}

func TestPermissionWork_RecordResourceProcessed(t *testing.T) {
	mockDB, pool := setupWorkMocks(t)
	metrics := &fakeQueryMetrics{}
	repo := NewPostgresPermissionWorkRepository(mockDB, metrics)

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery("SELECT payload FROM permission_update_work").
				WithArgs("row-1").
				WillReturnRows(pgxmock.NewRows([]string{"payload"}).AddRow([]byte(nil)))
			pool.ExpectExec("INSERT INTO authorization_tuples").
				WithArgs(pgxmock.AnyArg(), "svc-x", "role:r1", pgxmock.AnyArg(), "can_edit", "svc-x/contract:1", "").
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			pool.ExpectExec("DELETE FROM authorization_tuples").
				WithArgs("svc-x/contract:2", "can_view", "user:u1").
				WillReturnResult(pgxmock.NewResult("DELETE", 1))
			pool.ExpectExec("INSERT INTO authorization_resources").
				WithArgs("300", "svc-x", "svc-x/contract", "1").
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			pool.ExpectExec("DELETE FROM authorization_resources").
				WithArgs("300", "svc-x", "svc-x/contract", "2").
				WillReturnResult(pgxmock.NewResult("DELETE", 1))
			pool.ExpectExec("UPDATE permission_update_work").
				WithArgs("processed", nil, nil, "row-1").
				WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			pool.ExpectCommit()
			return pool.Begin(ctx)
		})

	err := repo.RecordResourceProcessed(
		context.Background(),
		"row-1",
		"svc-x",
		[]permissions.Tuple{{Subject: "role:r1#assignee", Relation: "can_edit", Object: "svc-x/contract:1"}},
		[]permissions.Tuple{{Subject: "user:u1", Relation: "can_view", Object: "svc-x/contract:2"}},
		[]permissions.ResourceRecord{{Tenant: "300", Service: "svc-x", ObjectType: "svc-x/contract", ObjectID: "1"}},
		[]permissions.ResourceRecord{{Tenant: "300", Service: "svc-x", ObjectType: "svc-x/contract", ObjectID: "2"}},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertObserveQuery(t, metrics, "record_resource_processed", false)
}

func TestPermissionWork_ListResourcesForBackfill(t *testing.T) {
	t.Run("all tenants keyset pagination", func(t *testing.T) {
		mockDB, pool := setupWorkMocks(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresPermissionWorkRepository(mockDB, metrics)

		rows := pgxmock.NewRows([]string{"seq_id", "tenant", "service", "object_type", "object_id"}).
			AddRow(int64(1), "300", "svc-x", "svc-x/contract", "c1").
			AddRow(int64(2), "301", "svc-x", "svc-x/contract", "c2").
			AddRow(int64(3), "302", "svc-x", "svc-x/contract", "c3")

		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM authorization_resources").
					WithArgs("svc-x", int64(0), 3).
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		recs, next, err := repo.ListResourcesForBackfill(context.Background(), "svc-x", "", 0, 2)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(recs) != 2 || next != 2 {
			t.Fatalf("got (%d recs, next=%d), want (2, 2)", len(recs), next)
		}
		assertObserveQuery(t, metrics, "list_resources_for_backfill", false)
	})

	t.Run("tenant filtered", func(t *testing.T) {
		mockDB, pool := setupWorkMocks(t)
		repo := NewPostgresPermissionWorkRepository(mockDB, nil)

		rows := pgxmock.NewRows([]string{"seq_id", "tenant", "service", "object_type", "object_id"}).
			AddRow(int64(5), "300", "svc-x", "svc-x/contract", "c5")

		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM authorization_resources").
					WithArgs("svc-x", "300", int64(0), 26).
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		recs, next, err := repo.ListResourcesForBackfill(context.Background(), "svc-x", "300", 0, 25)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(recs) != 1 || next != 0 || recs[0].ObjectID != "c5" {
			t.Fatalf("unexpected result: (%+v, next=%d)", recs, next)
		}
	})
}
