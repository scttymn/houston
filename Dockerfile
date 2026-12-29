FROM golang:1.27.5-bookworm AS base
COPY --from=docker:29-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker:29-cli /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
ENV CGO_ENABLED=0

FROM base AS dev
ENV CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -DSQLITE_SOUNDEX -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_ENABLE_OFFSET_SQL_FUNC -DSQLITE_ENABLE_DBPAGE_VTAB -DSQLITE_ENABLE_GEOPOLY" \
    GOFLAGS="-tags=nodynamic,timetzdata,netgo,osusergo,sqlite_omit_load_extension,sqlite_fts5,sqlite_math_functions,sqlite_dbstat,sqlite_stat4"
CMD ["bash"]

FROM base AS release-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN for os in darwin linux; do for arch in arm64 amd64; do \
      GOOS=$os GOARCH=$arch go build -trimpath \
        -ldflags "-s -w -X github.com/scttymn/houston/internal/cli.version=${VERSION}" \
        -o /dist/houston-$os-$arch ./cmd/houston || exit 1; \
    done; done

FROM scratch AS release
COPY --from=release-build /dist/ /
