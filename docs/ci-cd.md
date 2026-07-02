# CI/CD Notes

## Current Workflows

- `.github/workflows/ci.yml` runs on pushes and pull requests to `main`.
- `.github/workflows/docker-publish.yml` is manual and publishes service images to GitHub Container Registry.
- `.github/dependabot.yml` opens weekly dependency update pull requests for Go modules and GitHub Actions.

## First Push

```sh
git remote add origin git@github.com:YOUR_USER/YOUR_REPO.git
git add .
git commit -m "Initial Go backend repo"
git push -u origin main
```

## Local Checks

Run the same core checks locally before pushing:

```sh
make ci
```

Build all Docker images locally:

```sh
make docker-build
```

## Publishing Images

The publish workflow is intentionally manual. In GitHub, run **Publish Docker Images** and provide a tag such as `dev`, `staging`, or a release version.

Images are pushed as:

```text
ghcr.io/YOUR_USER/YOUR_REPO-gateway:TAG
ghcr.io/YOUR_USER/YOUR_REPO-user-service:TAG
ghcr.io/YOUR_USER/YOUR_REPO-chat-service:TAG
ghcr.io/YOUR_USER/YOUR_REPO-message-service:TAG
ghcr.io/YOUR_USER/YOUR_REPO-presence-service:TAG
ghcr.io/YOUR_USER/YOUR_REPO-notification-service:TAG
```

## Deployment Secrets

Do not commit real secrets. Configure deployment environments with secret values for:

- `MYSQL_DSN`
- `JWT_SECRET`
- `REDIS_ADDR`
- `NATS_URL`
- `PHONE_DEFAULT_COUNTRY_CODE`
- OTP/SMS provider values after SMS delivery is implemented
