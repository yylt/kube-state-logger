ARG GO_IMAGE=golang:1.26.0-bookworm
ARG RUNTIME_IMAGE=busybox:1.36
FROM ${GO_IMAGE} AS build
ARG GOPROXY=https://goproxy.cn,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /kube-state-logger ./cmd/kube-state-logger

FROM ${RUNTIME_IMAGE}
COPY --from=build /kube-state-logger /kube-state-logger
COPY --chmod=644 configs/default.yaml /etc/kube-state-logger/config.yaml
COPY LICENSE /LICENSE
RUN chmod 755 /etc/kube-state-logger
USER 65532:65532
ENTRYPOINT ["/kube-state-logger"]
CMD ["-config", "/etc/kube-state-logger/config.yaml"]
