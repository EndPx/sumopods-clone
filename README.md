# Container and AI Sandbox API

Backend source from the SumoPod submission project. It includes account and session APIs, sandbox credit accounting, container deployment, AI Playground endpoints, and a provider-neutral payment adapter. The public snapshot focuses on the API and application templates.

## Run the backend

Install Go 1.27, PostgreSQL, and Redis. Docker Compose can start the local database services. Review .env.example for host ports and environment settings. Configure your own development services and provider credentials.

    docker compose up -d
    cd backend
    go run .

Run the Go tests from backend with go test ./....

See [AI payments](docs/AI-PAYMENTS.md), [app templates](docs/APP-TEMPLATES.md), and the [data model](docs/ERD.md).

The original reviewer UI and branded submission materials are maintained separately. This repository contains the backend source, local demo workload, and application templates.
