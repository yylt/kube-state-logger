FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /kube-state-logger ./cmd/kube-state-logger

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /kube-state-logger /kube-state-logger
COPY configs/default.yaml /etc/kube-state-logger/config.yaml
COPY LICENSE /LICENSE
USER 65532:65532
ENTRYPOINT ["/kube-state-logger"]
CMD ["-config", "/etc/kube-state-logger/config.yaml"]
