# Chit Chat Go Backend

This folder is a Go conversion of the Java Spring Boot backend services. It is separate from the existing Java code and keeps the same public REST paths where practical.

## Services

- `cmd/gateway`: JWT validation, CORS, and reverse proxy routing.
- `cmd/user-service`: users, phone OTP, login/register compatibility, contact lookup.
- `cmd/chat-service`: private/group chat metadata and membership.
- `cmd/message-service`: messages, media uploads, NATS fanout, STOMP-over-WebSocket bridge.
- `cmd/presence-service`: Redis-backed presence and typing events.
- `cmd/notification-service`: NATS subscriber stub for notification work.

## Run With Docker

```sh
cp .env.example .env
docker compose up -d --build
```

Gateway: http://localhost:8080

The Go stack uses the same ports as the Java Docker stack, so stop the Java stack first if it is running.

## Local Development

Requirements:

- Go 1.23+
- Docker and Docker Compose

Useful commands:

```sh
make fmt
make ci
make docker-build
make compose-up
make compose-down
```

Build one service locally:

```sh
go build ./cmd/user-service
```

Or build every service into `./bin`:

```sh
make build
```

## Repository Setup

For a new GitHub repository:

```sh
git remote add origin git@github.com:YOUR_USER/YOUR_REPO.git
git add .
git commit -m "Initial Go backend repo"
git push -u origin main
```

CI runs from `.github/workflows/ci.yml` on pushes and pull requests to `main`. A manual image publishing workflow is available in `.github/workflows/docker-publish.yml`; see `docs/ci-cd.md`.

## Notes

- MySQL schema is created automatically by each service on startup.
- The message service supports raw STOMP WebSocket at `/ws/websocket` and SockJS-compatible `/ws/**` endpoints.
- Local Docker returns OTP development codes because `OTP_RETURN_CODE=true`.
- For production, set a strong `JWT_SECRET`, a real database password, `OTP_RETURN_CODE=false`, and connect SMS delivery inside the OTP flow.
