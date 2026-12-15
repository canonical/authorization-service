## 1. Rules

- [x] 1.1 Change the rule of `POST /api/v0/tenants` in `authz/model/services/tenant-service/rules.yaml`.
- [x] 1.2 Remove the rules of the 2 routes that do not exist, and increase the revision.
- [x] 1.3 Run `go run main.go seed validate` and `go run main.go authz validate`.
