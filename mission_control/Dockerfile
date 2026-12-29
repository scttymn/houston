FROM golang:1.27.5-bookworm AS toolchain
COPY --from=sqlc/sqlc:1.31.1 /workspace/sqlc /usr/local/bin/sqlc
RUN apt-get update && apt-get install -y --no-install-recommends sqlite3 && rm -rf /var/lib/apt/lists/*
ENV CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -DSQLITE_SOUNDEX -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_ENABLE_OFFSET_SQL_FUNC -DSQLITE_ENABLE_DBPAGE_VTAB -DSQLITE_ENABLE_GEOPOLY" \
    GOFLAGS="-buildvcs=false -tags=nodynamic,timetzdata,netgo,osusergo,sqlite_omit_load_extension,sqlite_fts5,sqlite_math_functions,sqlite_dbstat,sqlite_stat4"
RUN go install github.com/a-h/templ/cmd/templ@v0.3.1118
WORKDIR /app

FROM toolchain AS dev
WORKDIR /app/mission_control
ENV GANTRY_ENV=development ADDR=:8080 DATA_DIR=/data GOMODCACHE=/app/mission_control/.cache/go/mod GOCACHE=/app/mission_control/.cache/go/cache
CMD ["templ", "generate", "--watch", "-path", "/app/mission_control", "--watch-pattern=(.+\\.go$)|(.+\\.templ$)|(.+\\.js$)|(.+\\.css$)|(.+\\.sql$)", "--cmd=go run ./cmd/mission-control"]

FROM toolchain AS test
ENV GANTRY_ENV=test
COPY go.mod go.sum ./
RUN go mod download
COPY . .
WORKDIR /app/mission_control
RUN templ generate -path /app/mission_control
RUN --mount=type=cache,id=mission-control-assets,target=/cache/assets,sharing=locked \
    go run ./cmd/mission-control assets /cache/assets && cp -a /cache/assets/. assets/built/
CMD ["sh", "-c", "go vet ./... && go test ./..."]

FROM toolchain AS build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
WORKDIR /app/mission_control
RUN --mount=type=cache,id=mission-control-assets,target=/cache/assets,sharing=locked \
    --mount=type=cache,id=mission-control-go,target=/root/.cache/go-build \
    templ generate -path /app/mission_control && go run ./cmd/mission-control assets /cache/assets && cp -a /cache/assets/. assets/built/ \
 && go build -trimpath -ldflags "-s -w -linkmode external -extldflags -static" -o /out/app ./cmd/mission-control

FROM debian:bookworm-slim AS production
COPY --from=docker:29-cli /usr/local/bin/docker /usr/local/bin/docker
RUN apt-get update -qq \
 && apt-get install --no-install-recommends -y ca-certificates git openssh-client sqlite3 \
 && rm -rf /var/lib/apt/lists /var/cache/apt/archives \
 && groupadd --system --gid 1000 houston && useradd houston --uid 1000 --gid 1000 --create-home --shell /bin/sh \
 && mkdir /data && chown 1000:1000 /data
COPY --from=build /out/app /app
USER 1000:1000
ENV ADDR=:80 DATA_DIR=/data
EXPOSE 80
ARG HOUSTON_VERSION=""
ARG HOUSTON_SOURCE_SHA=""
ENV HOUSTON_VERSION=$HOUSTON_VERSION \
    HOUSTON_SOURCE_SHA=$HOUSTON_SOURCE_SHA
ENTRYPOINT ["/app"]
