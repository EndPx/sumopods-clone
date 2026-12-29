# App templates

Open **Apps (Services) → Add App** to choose a template. **Self-host** templates download a Docker Compose file for a machine you operate. The **Vendor setup** card opens the original deployment guide for SumoRouter.

The catalog uses each app's original logo. [n8n Brand System](https://guidelines.n8n.design/logo) · [Hermes Agent](https://hermesagent.com/) · [QwenPaw](https://github.com/agentscope-ai/QwenPaw/blob/v2.3.1/website/public/evaluation/logos/qwenpaw.png) · [SumoRouter](https://sumorouter.com/)

## Run the n8n templates locally

From the project root, start the base automation template:

```sh
docker compose -f frontend/public/app-templates/n8n.compose.yaml up -d
```

Open [localhost:5678](http://localhost:5678) and complete n8n's owner setup.

For the media-processing variant, Docker Compose builds a local image from the official n8n image and adds the FFmpeg and ffprobe binaries:

```sh
docker compose -f frontend/public/app-templates/n8n-ffmpeg.compose.yaml up -d --build
```

Open [localhost:5679](http://localhost:5679). Both definitions bind their HTTP ports to loopback and use separate named volumes for workflow data. Run `docker compose -f <file> down` to stop either stack and keep its data.

The images in the templates are pinned by digest. The [n8n Community License](https://github.com/n8n-io/n8n/blob/master/LICENSE.md?plain=1) covers qualifying self-hosted uses. Review the [n8n license FAQ](https://github.com/n8n-io/n8n-docs/blob/main/docs/n8n-community-license/license-faq.md) before offering hosted workflow access to customers.

## Set up Hermes locally

The Hermes template uses the official Linux amd64 image and stores its configuration in a Docker volume. Run the vendor's setup wizard in a terminal and choose a model provider there:

```sh
docker compose -f frontend/public/app-templates/hermes.compose.yaml run --rm hermes setup
docker compose -f frontend/public/app-templates/hermes.compose.yaml run --rm hermes
```

The template starts an interactive session after configuration. It publishes no ports and mounts only its own configuration volume. [Hermes Docker setup](https://hermesagent.com/docs/user-guide/docker)

## Run QwenPaw locally

The template uses the official AgentScope image with separate Docker volumes for workspace data, model credentials, and backups.

```sh
docker compose -f frontend/public/app-templates/qwenpaw.compose.yaml up -d
```

Open [localhost:8088](http://localhost:8088) and configure your model provider in the console. [AgentScope quickstart](https://github.com/agentscope-ai/QwenPaw/blob/v2.3.1/website/public/docs/quickstart.en.md)

## Set up SumoRouter

Follow the vendor's guide for registry access, PostgreSQL, Redis, and first-time setup. [SumoRouter setup](https://docs.sumorouter.com/admin/self-hosting)
