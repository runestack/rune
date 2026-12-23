# Logging Service Examples for Rune

This directory contains example services that generate logs for trying out `rune logs`.

## Building and Running the Docker Images

### Building the Log Generator

```bash
# From the project root
docker build -t rune-log-generator:bash -f examples/logging/log-generator/Dockerfile .
```

### Running the Log Generator Locally

```bash
docker run -it --name log-generator rune-log-generator:bash
```

You can adjust the log generation interval using the `LOG_INTERVAL` environment variable (in milliseconds):

```bash
docker run -it --name log-generator -e LOG_INTERVAL=200 rune-log-generator:bash
```

## Deploying to Rune

### Deploy the Log Generator Service

```bash
rune cast examples/logging/log-generator/service.yaml --release log-generator
```

### View Logs

```bash
rune logs log-generator
```

To filter for specific log levels:

```bash
rune logs log-generator --pattern="ERROR"
```

To show only the last 10 log entries:

```bash
rune logs log-generator --tail=10
```

## Cleanup

To remove the services from Rune:

```bash
rune delete service log-generator
```

To remove the Docker containers:

```bash
docker rm -f log-generator
``` 