FROM golang:1-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /qrgo .

FROM alpine:3.22
COPY --from=build /qrgo /usr/local/bin/qrgo
ENV QR_DB=/data/qr.db
ENTRYPOINT ["qrgo"]
