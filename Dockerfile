# Single-binary build for krow.
#
# CGO_ENABLED=0 is not an optimisation here, it is the whole reason the storage layer
# is modernc.org/sqlite (pure Go) rather than mattn/go-sqlite3 (cgo): a distroless
# static image has no libc to link against.
#
# Both base images are pinned by digest with the tag recorded beside it — the same rule the
# runtime catalog follows, and for the same reason: a tag can move under you, and an image
# nobody chose is an image nobody can roll back to. Renovate updates the digest and records
# which tag it observed it on.
#
# The tag is written in the FROM and not only in a comment, because Renovate reads the FROM. Given a
# bare digest it follows `latest`: its proposal for this file, green in CI, moved the builder to Go
# 1.27 under a comment saying 1.26.10, and the runtime to distroless:latest, which runs as root.

# Resolved 2026-11-06.
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
# Dependencies in their own layer: they change far less often than the source, so a
# code-only edit reuses the download rather than repeating it.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# -buildvcs=false because the build context may arrive without .git (CI does this, and so
# does `docker build` from an archive); a missing repository must not fail the image.
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/krow ./cmd/krow
# Created here so the named volume mounted at /data inherits nonroot ownership.
# Docker seeds a fresh volume from the image path, ownership included; without this
# the volume is root-owned and a nonroot process cannot create meta.db in it.
RUN mkdir -p /out/data/logs

# Resolved 2026-11-06. Currently the same image as
# distroless/static:nonroot; the debian13 name is written out so moving to the next Debian is
# a visible change here rather than something that arrives under a moving tag.
#
# `static` rather than `base`: the binary is pure Go and needs no libc, so this image has no
# shell, no package manager and no interpreter. That is also why the HEALTHCHECK below calls
# the application binary — there is nothing else in here to call, which is the point.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931
COPY --from=build --chown=65532:65532 /out/data /data
# Default runtime catalog, baked in. In cluster a ConfigMap mounted over
# /etc/krow/catalog replaces it; the image ships a working default so a fresh
# install has runtimes before anyone has configured anything.
COPY catalog /etc/krow/catalog
COPY --from=build /out/krow /krow
USER 65532:65532
EXPOSE 8080

# Readiness, not liveness: this reports whether the instance can actually serve — database
# reachable, migrations applied, at least one runtime loaded — so `docker compose up --wait`
# releases when the UI works rather than when the process exists.
#
# start-period covers the first boot, which applies migrations and, in demo mode, seeds a
# week of generated history before it starts listening.
HEALTHCHECK --interval=10s --timeout=5s --start-period=60s --retries=3 \
    CMD ["/krow", "-healthcheck"]

ENTRYPOINT ["/krow"]
