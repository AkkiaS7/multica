# Release runbook

## Normal release

从已评审合入的 `selfhost` 提交发布，例如推送
`v0.13.0-selfhost.1`。Release 先核对 tag 格式及提交归属，
再运行 Go 测试与 `govulncheck`。验证通过后，分别在原生 amd64
和 arm64 runner 构建 backend、web、collab、docs，并将多架构镜像推送到 GHCR。
发布完成后逐个回读镜像 tag、digest 和平台。

通过验证后，GoReleaser 同时构建 Linux、macOS、Windows 的 amd64 和 arm64
CLI 包。CLI 默认从 fork 的 GitHub Release 更新。四个镜像清单均发布成功后，
发布 job 把六个 CLI 包和 `checksums.txt` 上传到同 tag 的草稿，下载回读并
校验 SHA-256，再转为正式 Release 并设为 latest。失败后可重跑原 workflow
继续未发布的草稿。已发布的资产保持原样，修复时递增 tag 的 `selfhost.N`。

CI and release jobs require Go `~1.27.5`: at least 1.27.5, while accepting
newer 1.27 patches. This security floor is independent of the development
minimum in `server/go.mod`. A plain `1.27.x` can resolve to an older patch
while the `setup-go` version manifest catches up with an official Go release.
When raising the security floor, update all Go workflows and the pinned
Go builder image in `Dockerfile` together so shipped binaries also receive
the fixes.

## Emergency vulnerability-scan bypass

Use the bypass only when `govulncheck` itself or its live vulnerability database
is unavailable, or when maintainers have documented a confirmed false positive
that blocks an urgent release. Never use it to publish a release with an
unresolved reachable vulnerability.

1. Record the reason and maintainer approval in the release issue or pull
   request, and confirm no other release is in progress.
2. In **Settings → Secrets and variables → Actions → Variables**, set the
   repository variable `ALLOW_VULN_BYPASS_FOR_TAG` to the exact release tag,
   for example `v0.18.4-selfhost.1`.
3. Re-run the failed Release workflow for that tag. A different tag, an empty
   value, or any typo keeps the scan enabled.
4. Confirm the verification log contains the explicit bypass warning and retain
   the workflow URL in the incident record.
5. Delete `ALLOW_VULN_BYPASS_FOR_TAG` immediately after the release run
   completes. The tag-scoped value prevents a concurrent release with another
   tag from inheriting the bypass.

Every Go binary retains its compiler version in the standard Go build metadata;
use `go version -m <binary>` when auditing a downloaded release artifact.
