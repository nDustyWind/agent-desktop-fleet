`scripts/build-agent.sh` (or `go generate ./internal/agentbin`) puts the Linux builds of
adf-agent here as `adf-agent-linux-amd64.gz` and `adf-agent-linux-arm64.gz`, and `go build`
embeds them in adf. Release builds always run it. A build without them still works: desktops
then use the slower exec path for every action.
