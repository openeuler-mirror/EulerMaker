FROM golang:1.27.2-bookworm AS builder

ENV GOPROXY=https://goproxy.cn,direct
ENV CGO_ENABLED=0
ENV GOOS=linux

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG GIT_COMMIT=unknown
RUN go build -ldflags="-s -w -X ebs-runner/pkg/runner.agentVersion=${GIT_COMMIT}" -o ebs-runner ./cmd/runner/

FROM openeuler/openeuler:24.03-lts-sp4

RUN dnf update -y && \
    dnf install -y ca-certificates shadow-utils bash && \
    dnf clean all

RUN groupadd ebs && useradd -g ebs -s /sbin/nologin ebs

WORKDIR /app

COPY --from=builder /build/ebs-runner .

RUN mkdir -p /var/lib/ebs-runner /etc/ebs/certs && \
    chown -R ebs:ebs /app /var/lib/ebs-runner /etc/ebs

USER ebs

ENTRYPOINT ["/app/ebs-runner"]
