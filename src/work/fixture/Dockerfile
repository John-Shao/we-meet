# Disposable provider-fixture image.  The digests pin the exact builder/runtime
# bytes; the Work Go binaries and Node dependency tree come from this checkout.
FROM golang:1.27@sha256:898838c455eecb68ed7b0b6f0635630ebdd657e732f07a23d0ab475007a52c36 AS golang

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY contracts ./contracts
COPY migrations ./migrations

ARG TARGETARCH=amd64
RUN mkdir -p /out; \
    set -eu; \
    for command in \
      work-api work-authz work-content-proxy work-egress work-relay work-worker \
      work-migrate work-e2e-seed work-provider-setup work-reconcile work-e2e-provider; \
    do \
      CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH}" \
        go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
        -o "/out/${command}" "./cmd/${command}"; \
    done


FROM node:22-bookworm@sha256:63538dfe497cc29dfafdda25ada09b46db68a3f4cc205abf1f5d6bf0913f3384 AS node-deps

WORKDIR /runtime
COPY node/package.json node/package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund && npm cache clean --force
COPY node/bin ./bin
COPY node/src ./src
RUN node --version


FROM node:22-bookworm@sha256:63538dfe497cc29dfafdda25ada09b46db68a3f4cc205abf1f5d6bf0913f3384

RUN groupadd --system --gid 10001 work \
    && useradd --system --uid 10001 --gid work --home-dir /tmp work \
    && mkdir -p /var/lib/work/content \
    && chown 10001:10001 /var/lib/work/content

WORKDIR /opt/work/runtime
COPY --from=node-deps /runtime ./
COPY --from=golang /out/ /usr/local/bin/

ENV HOME=/tmp
USER 10001:10001
CMD ["sleep", "infinity"]
