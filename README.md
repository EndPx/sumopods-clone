# Container and AI Sandbox API

Backend source from the SumoPod submission project. It includes account and session APIs, sandbox credit accounting, container deployment, AI Playground endpoints, and a payment-provider adapter. This public snapshot includes the backend, a local demo workload, and application templates.

## Run the backend

Install Go 1.27, PostgreSQL, Redis, and Docker Compose. Review [.env.example](.env.example) and configure your own local services and provider credentials.

```sh
docker compose up -d
cd backend
go run .
```

Run the Go tests from the backend directory.

```sh
go test ./...
```

## Documentation

- [AI payments](docs/AI-PAYMENTS.md)
- [Application templates](docs/APP-TEMPLATES.md)
- [Data model](docs/ERD.md)

The reviewer frontend and branded submission materials are maintained separately.
