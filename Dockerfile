# Go build stage
FROM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./

# Fetch and compile the heavy dependencies so they land in the Go build cache
# in a layer that changes only when go.mod/go.sum do. Env and flags must match
# the final go build exactly, or the cache entries are not reused.
#
# This list has to keep up with what cmd/bifrost links. It once named only
# client-go, go-oidc and oauth2 while the server had grown kustomize, the
# Cloud Build client (which brings gRPC and Google's auth stack) and cron.
# Those were then compiled by the final build on EVERY commit, 34 s of it,
# and written into that step's layer, 761 MB, which the build then spent
# another 28 s exporting to the cache where no later build could reuse it.
# When the final build gets slow, compare this list with:
#   go list -f '{{join .Imports "\n"}}' ./... | grep '\.' | grep -v eswan18/bifrost | sort -u
#
# There is no `go mod download` before it: that fetches every module go.mod
# names, the test-only ones too. Building these packages fetches what the
# server links. The downloaded archives are deleted once unpacked. A
# dependency not reachable from this list is fetched by the final build
# instead: slower, never wrong.
RUN CGO_ENABLED=0 GOOS=linux go build \
    k8s.io/client-go/kubernetes \
    k8s.io/client-go/dynamic \
    k8s.io/client-go/rest \
    k8s.io/client-go/restmapper \
    k8s.io/client-go/tools/clientcmd \
    k8s.io/api/batch/v1 \
    k8s.io/api/core/v1 \
    k8s.io/apimachinery/pkg/apis/meta/v1/unstructured \
    sigs.k8s.io/kustomize/api/krusty \
    sigs.k8s.io/kustomize/api/resmap \
    sigs.k8s.io/kustomize/kyaml/filesys \
    sigs.k8s.io/yaml \
    google.golang.org/api/cloudbuild/v1 \
    github.com/coreos/go-oidc/v3/oidc \
    github.com/robfig/cron/v3 \
    golang.org/x/oauth2 \
    golang.org/x/oauth2/google \
    golang.org/x/term \
    && find /go/pkg/mod/cache/download -name '*.zip' -delete

COPY . .

# -s -w leaves out the symbol table and debug information: a smaller binary
# to push and pull, with panics still printing their stack traces. They are
# linker flags, so they do not change what the precompile layer above caches.
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-s -w" -o bifrost ./cmd/bifrost

# Runtime
FROM alpine:latest

RUN apk --no-cache add ca-certificates \
    && adduser -D -u 1000 appuser

WORKDIR /app

# style.css is hand-written and committed (no build step); ship it as-is.
COPY --from=builder /build/bifrost .
COPY --from=builder /build/templates ./templates
COPY --from=builder /build/static ./static

USER appuser

EXPOSE 8080

ENV HTTP_ADDRESS=:8080
ENV TEMPLATES_DIR=/app/templates
ENV STATIC_DIR=/app/static

CMD ["./bifrost"]
