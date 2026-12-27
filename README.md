# qrgo

## Run locally
    go mod tidy
    go run .        # http://localhost:8080

Settings: QR_BASE_URL, QR_ADDR (:8080), QR_DB (qr.db).

## docker-compose service
    qrgo:
      build: ./qrgo
      user: "1000:1000"
      environment:
        QR_BASE_URL: https://qr.example.nl   # set BEFORE printing codes
      volumes:
        - /docker/data/qrgo:/data            # create it first, owned by 1000
      restart: unless-stopped

## Caddyfile (only /r/* is public)
    qr.example.nl {
        @private not path /r/*
        forward_auth @private authelia:9091 {
            uri /api/authz/forward-auth
            copy_headers Remote-User Remote-Groups
        }
        reverse_proxy qrgo:8080
    }

Copy the forward_auth lines from your existing Authelia site if they differ,
and make sure Authelia's access_control has a rule for this domain.
Do not publish port 8080: the dashboard has no login of its own.
