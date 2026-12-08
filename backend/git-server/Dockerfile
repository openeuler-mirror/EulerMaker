FROM golang:1.27.2-bookworm AS builder

ENV GOPROXY=https://goproxy.cn,direct
ENV CGO_ENABLED=0
ENV GOOS=linux

WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -ldflags="-s -w" -o git-server ./cmd/git-server

FROM openeuler/openeuler:24.03-lts-sp4

RUN dnf update -y && \
    dnf install -y ca-certificates curl git openssh-clients shadow-utils && \
    test -x "$(git --exec-path)/git-http-backend" && \
    dnf clean all && \
    groupadd ebs && useradd -g ebs -s /sbin/nologin ebs

WORKDIR /app
COPY --from=builder /build/git-server /app/git-server
RUN mkdir -p /var/lib/ebs-git && chown -R ebs:ebs /app /var/lib/ebs-git

USER ebs
VOLUME ["/var/lib/ebs-git"]
EXPOSE 8080
ENTRYPOINT ["/app/git-server"]
