# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

# Supply locally cached builder stages from the existing API/Git Dockerfiles,
# and a cached Linux runtime image already containing Python >=3.11.
ARG API_BUILDER_IMAGE
ARG GIT_BUILDER_IMAGE
ARG RUNNER_BASE_IMAGE
FROM ${API_BUILDER_IMAGE} AS api
RUN test ! -L /fixture && test ! -e /fixture/source && mkdir -p /fixture/source
WORKDIR /fixture/source
COPY source/ ./
ENV GOWORK=off GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 \
    GOFLAGS="-mod=readonly" GOEXPERIMENT="" \
    HOME=/fixture/source/.gitstore/build/home \
    TMPDIR=/fixture/source/.gitstore/build/scratch GOCACHE=/fixture/source/.gitstore/build/go-cache \
    GOMODCACHE=/fixture/source/.gitstore/build/go-mod
RUN test -d .isolated-go-cache/download \
    && test ! -e "$GOMODCACHE" && test ! -e "$GOCACHE" \
    && mkdir -p /fixture/source/.gitstore/build/scratch /fixture/source/.gitstore/build/out \
       /fixture/source/.gitstore/build/go-cache "$HOME" "$GOMODCACHE/cache" \
    && cp -R .isolated-go-cache/download "$GOMODCACHE/cache/download" \
    && cd gitstore-api \
    && go build -trimpath -o /fixture/source/.gitstore/build/out/cli ./cmd/server \
    && go test -c -trimpath -o /fixture/source/.gitstore/build/out/api ./internal/app \
    && cd /fixture/source/tests/integration \
    && go test -c -trimpath -run '^TestCapabilitiesDiscoveryProtectedAndMetadataIntegration$' \
       -o /fixture/source/.gitstore/build/out/capabilities-discovery . \
    && go version > /fixture/source/.gitstore/build/out/go-toolchain

FROM ${GIT_BUILDER_IMAGE} AS git
ARG RUST_TOOLCHAIN
RUN test ! -L /fixture && test ! -e /fixture/source && mkdir -p /fixture/source
WORKDIR /fixture/source
COPY source/ ./
ENV CARGO_NET_OFFLINE=true CARGO_TARGET_DIR=/fixture/source/.gitstore/build/cargo-target \
    CARGO_HOME=/fixture/source/.gitstore/build/cargo-home \
    RUSTFLAGS="" CARGO_ENCODED_RUSTFLAGS="" \
    TMPDIR=/fixture/source/.gitstore/build/scratch RUSTUP_TOOLCHAIN=${RUST_TOOLCHAIN}
RUN mkdir -p /fixture/source/.gitstore/build/scratch /fixture/source/.gitstore/build/out \
    && if test -d .isolated-cargo-vendor/vendor; then \
         test ! -e "$CARGO_HOME" && mkdir -p "$CARGO_HOME" \
         && cp -R .isolated-cargo-vendor/vendor "$CARGO_HOME/vendor" \
         && cp .isolated-cargo-vendor/config.toml "$CARGO_HOME/config.toml"; \
       fi \
    && cd gitstore-git-service \
    && cargo build --release --offline --locked \
    && cp /fixture/source/.gitstore/build/cargo-target/release/git-service /fixture/source/.gitstore/build/out/git \
    && rustc --version > /fixture/source/.gitstore/build/out/rust-toolchain

FROM ${RUNNER_BASE_IMAGE} AS runtime
ARG SOURCE_SHA256
LABEL dev.gitstore.isolated-source-sha256=${SOURCE_SHA256}
USER 0:0
RUN test ! -L /fixture && test ! -e /fixture/source && mkdir -p /fixture/source
WORKDIR /fixture/source
COPY source/ ./
COPY --from=api /fixture/source/.gitstore/build/out/api /fixture/source/.gitstore/build/out/cli /fixture/source/.gitstore/build/out/capabilities-discovery /fixture/source/.gitstore/build/out/go-toolchain /opt/fixture/artifacts/
COPY --from=git /fixture/source/.gitstore/build/out/git /fixture/source/.gitstore/build/out/rust-toolchain /opt/fixture/artifacts/
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=""
RUN python3 scripts/isolated-runner.py seal --root /fixture/source --artifacts /opt/fixture/artifacts \
    && chmod 0444 .isolated-source.json
USER 65532:65532
ENTRYPOINT ["python3", "/fixture/source/scripts/isolated-runner.py", "runtime"]
CMD []
