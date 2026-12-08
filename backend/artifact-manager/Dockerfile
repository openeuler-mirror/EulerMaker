FROM golang:1.27.2-bookworm AS builder

ENV GOPROXY=https://goproxy.cn,direct
ENV CGO_ENABLED=0
ENV GOOS=linux

WORKDIR /build/backend/artifact-manager

COPY api/go.mod api/go.sum /build/api/
COPY backend/artifact-manager/go.mod backend/artifact-manager/go.sum ./
RUN go mod download
COPY api /build/api
COPY backend/artifact-manager .
RUN go build -ldflags="-s -w" -o /artifact-manager ./cmd/

FROM openeuler/openeuler:24.03-lts-sp4

RUN dnf update -y && \
    dnf install -y ca-certificates xz-libs createrepo_c rpm rpm-sign gnupg2 shadow-utils tar curl && \
    dnf clean all

# Pin the legacy client protocol used by the deployed Signatrust service.
RUN set -eu; \
    arch="$(uname -m)"; \
    case "$arch" in \
        x86_64) asset=client-glibc-x86-64.tar.gz; sha256=539c67339f448ee1317b511d0fa09434b160fe111c78c2744d192a7f783fd55e ;; \
        aarch64) asset=client-glibc-aarch64.tar.gz; sha256=bd2b8fe7bba8a3295d746c4924a56613826bdfa90b5e961e6e95662250a3c331 ;; \
        *) echo "unsupported Signatrust client architecture: $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://atomgit.com/openeuler/signatrust/releases/download/v1.0.0-rc.4/${asset}" -o /tmp/signatrust-client.tar.gz; \
    printf '%s  %s\n' "$sha256" /tmp/signatrust-client.tar.gz | sha256sum -c -; \
    tar -xzf /tmp/signatrust-client.tar.gz -C /tmp client; \
    install -m 0755 /tmp/client /usr/bin/client; \
    /usr/bin/client --help >/dev/null; \
    rm /tmp/signatrust-client.tar.gz /tmp/client

RUN groupadd ebs && useradd -g ebs -s /sbin/nologin ebs

WORKDIR /app

COPY --from=builder /artifact-manager .

RUN mkdir -p /var/lib/ebs-artifacts && \
    chown -R ebs:ebs /app /var/lib/ebs-artifacts

USER ebs

VOLUME ["/var/lib/ebs-artifacts"]
EXPOSE 8081

ENTRYPOINT ["/app/artifact-manager"]
