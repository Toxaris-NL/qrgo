FROM golang:1-alpine AS build
WORKDIR /src
COPY . .
RUN go mod tidy && CGO_ENABLED=0 go build -o /qrgo .

FROM alpine:3.22
COPY --from=build /qrgo /usr/local/bin/qrgo
ENV QR_DB=/data/qr.db
ENTRYPOINT ["qrgo"]
