# syntax=docker/dockerfile:1
# ContractOps images. One build stage, one tiny runtime image per binary:
#   docker build --target api     -t contractops-api .
#   docker build --target worker  -t contractops-worker .
#   docker build --target migrate -t contractops-migrate .
# Runtime images are distroless/static, run as a non-root user and hold no shell.
# The API image contains NO signing code (see internal/api/arch_test.go).

FROM golang:1.26 AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    for b in api worker migrate token; do \
      go build -ldflags "-s -w -X main.version=${VERSION}" -o /out/$b ./cmd/$b || exit 1; \
    done

FROM gcr.io/distroless/static-debian12:nonroot AS api
COPY --from=build /out/api /usr/local/bin/api
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=4s --start-period=10s --retries=3 CMD ["/usr/local/bin/api", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/api"]

FROM gcr.io/distroless/static-debian12:nonroot AS worker
COPY --from=build /out/worker /usr/local/bin/worker
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/worker"]

FROM gcr.io/distroless/static-debian12:nonroot AS migrate
COPY --from=build /out/migrate /usr/local/bin/migrate
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/migrate"]
CMD ["up"]

# Operator tool: generate an API token and its clients-file entry.
FROM gcr.io/distroless/static-debian12:nonroot AS token
COPY --from=build /out/token /usr/local/bin/token
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/token"]
