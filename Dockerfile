FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/boothchecker ./cmd/boothchecker

FROM gcr.io/distroless/static-debian12:latest

ENV TZ=Asia/Seoul
WORKDIR /root/boothchecker

COPY --from=builder /out/boothchecker /usr/local/bin/boothchecker

ENTRYPOINT ["/usr/local/bin/boothchecker"]
