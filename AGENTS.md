# Agent notes

- This repository is public. Nothing about real clusters, hosts, LAN
  addresses, serial numbers or accounts belongs in it: use documentation
  addresses (192.168.1.x, 198.51.100.x) and made-up fixtures. Don't push or
  tag without being asked; release-please makes the tags (see README,
  *Releases*).
- The app runs as one image with different commands: the web server, the
  recorder, and one process per job in `internal/app/jobs.go` (`-loop`, or
  `-scheduled` from a cron scheduler). `docker-compose.yml` is the
  self-hosting stack; `TestComposeRunsEveryJob` keeps its services equal to
  the job list.
- Run `go vet ./... && TEST_DATABASE_URL='postgres://solar:solar@localhost:5432/solar?sslmode=disable' go test ./...`
  against a PostgreSQL server (without `TEST_DATABASE_URL` the database
  tests are skipped; a throwaway one:
  `docker run -d --name solar-test-pg -e POSTGRES_USER=solar -e POSTGRES_PASSWORD=solar -p 127.0.0.1:5432:5432 postgres:19-alpine`)
  and, for changes under web/, `npm --prefix web run typecheck && npm --prefix web test`.
- The battery plan comes from evcc's optimizer (`internal/evopt`, `internal/planner/optimizer.go`); there is
  no planner to fall back to. Tests use the fake in `internal/evopt/evopttest`; `TestRealOptimizer` runs
  against the real one when `TEST_OPTIMIZER_URL` is set (start the image `docker-compose.yml` pins with
  `-p 127.0.0.1:7050:7050`). CI uses the same image: change both together.
- Before every commit of Go code, run the CI's linter too (the `lint` job
  fails the workflow on any finding, e.g. an unchecked error):
  `docker run --rm -v "$PWD":/src -w /src -e GOTOOLCHAIN=auto -v solar-golangci-cache:/root/.cache golangci/golangci-lint:v2.16 golangci-lint run --timeout 10m ./...`
  must report `0 issues.` Use the version `.github/workflows/ci.yml` pins.
- Commits follow Conventional Commits: release-please reads them for the
  next version and the changelog (`feat:` minor, `fix:`/`perf:` patch, `!`
  or `BREAKING CHANGE:` major).
- The schema is `internal/db/migrations/NNNN_name.sql`. A schema change is a
  new file; never edit a migration that was released. The web server rolls
  out with a surge, so the previous release keeps serving on the migrated
  schema: keep migrations backward compatible.
- The guard, car and MQTT loops run only in the web pod that holds the
  leader lock (`internal/app/leader.go`); anything new that must run once
  goes into `RunLeader`'s loops, not straight into `main`.
- A new job, command, env var or port goes into `docker-compose.yml` here,
  and has to reach any other deployment before the release that needs it;
  say so when you make such a change.
- A read-only instance (`CONTROL_ENABLED=false`, optionally behind the
  `modbus-proxy` command) must never write to the house. Anything new that writes to a device must honour `App.ReadOnly`.
