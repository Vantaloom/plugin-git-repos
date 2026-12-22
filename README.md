# Vantaloom plugin-git-repos

Standalone repository for Vantaloom plugin `builtin.git-repos`, written in Go.

- Local development expects the main repository checked out at `../../Vantaloom-ui`: the Go SDK and the generated protocol code come from there (`replace` in `go.mod`).
- Built and released across 6 platforms (`linux/darwin/windows × amd64/arm64`) by the shared release workflow (`release-plugin.yml` on the `plugin-sdk` branch of `Vantaloom/Vantaloom-plugins`).
- Each release holds one signed `.vtlx` package per platform.
- Versions 3.1.x were written in Rust. That source is in the Git history.
