package config

// PackageHosts is what a workspace whose egress is limited, with package_managers, reaches
// beyond its own list (#1320): the registries and downloads of the package managers and
// language runtimes a workspace's build reaches, added by billet at each start as the coding
// agents' hosts are (AgentHosts). The one list; each entry from its vendor's documentation,
// read 2026-12-03, or where that names none, from the list of the package managers' hosts
// Claude Code's cloud environments allow at their Limited level
// (https://code.claude.com/docs/en/cloud-environments, read 2026-12-03), cited as prior art.
// Measured on 2026-12-04 by a limited workspace on a real Firecracker host running each tool
// with nothing else on its list (internal/e2e's realpublic test): npm, Yarn, pip, Go, Maven,
// RubyGems and the runtimes' downloads fetched; apt needed packages.microsoft.com besides
// Ubuntu's archive.
//
//   - npm: registry.npmjs.org, "npm is configured to use the npm public registry at
//     https://registry.npmjs.org by default" (https://docs.npmjs.com/cli/v11/using-npm/registry).
//   - Yarn: registry.yarnpkg.com, Yarn's mirror of it (the Claude Code list).
//   - PyPI: pypi.org, its index (https://docs.pypi.org/api/index-api/), and
//     files.pythonhosted.org, where its files are (the Claude Code list).
//   - crates.io: crates.io, its API and download endpoint
//     (https://doc.rust-lang.org/cargo/reference/registry-index.html), index.crates.io, its
//     sparse index, and static.crates.io, where downloads are sent (the Claude Code list).
//   - Go: proxy.golang.org and sum.golang.org, GOPROXY's and GOSUMDB's defaults
//     (https://go.dev/ref/mod).
//   - Docker Hub: registry-1.docker.io, auth.docker.io and production.cloudfront.docker.com
//     (https://docs.docker.com/desktop/setup/allow-list/), and production.cloudflare.docker.com
//     (the Claude Code list).
//   - GitHub's container registry: ghcr.io
//     (https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry),
//     and pkg-containers.githubusercontent.com, where its layers are served.
//   - Quay: quay.io, cdn.quay.io, and cdn01.quay.io, where a layer's download was redirected
//     to (measured 2026-12-04, three times, from quay.io/v2's blob endpoint); another CDN
//     name Quay sends a download to is not added until it is measured.
//   - Maven Central: repo.maven.apache.org, "By default, Maven will download from the
//     central repository"
//     (https://maven.apache.org/guides/introduction/introduction-to-repositories.html), and
//     repo1.maven.org, its other name.
//   - RubyGems: rubygems.org and index.rubygems.org, its compact index (the Claude Code list).
//   - Runtimes: nodejs.org (Node), www.python.org (Python), go.dev and dl.google.com (Go's
//     downloads), static.rust-lang.org (rustup's).
//   - Ubuntu's archive: archive.ubuntu.com, security.ubuntu.com and ports.ubuntu.com, and
//     mirrors.edge.kernel.org, the mirror billet's guest image installs from
//     (scripts/build-guest-image.sh).
//   - Microsoft's Linux repository: packages.microsoft.com, which the guest image's apt
//     sources name for .NET, PowerShell and the Azure CLI
//     (scripts/runner-images/upstream/images/ubuntu/scripts/build/install-ms-repos.sh), so an
//     apt-get update there fails without it (measured 2026-12-04).
//
// GitHub's release downloads are not here: every list reaches them already
// (GitHubRunnerEndpoints). Every entry is a name, never a wildcard, and every one fits
// PackageHostsReserve.
func PackageHosts() []string {
	return []string{
		"registry.npmjs.org", "registry.yarnpkg.com",
		"pypi.org", "files.pythonhosted.org",
		"crates.io", "index.crates.io", "static.crates.io",
		"proxy.golang.org", "sum.golang.org",
		"registry-1.docker.io", "auth.docker.io", "production.cloudfront.docker.com",
		"production.cloudflare.docker.com",
		"ghcr.io", "pkg-containers.githubusercontent.com",
		"quay.io", "cdn.quay.io", "cdn01.quay.io",
		"repo.maven.apache.org", "repo1.maven.org",
		"rubygems.org", "index.rubygems.org",
		"nodejs.org", "www.python.org", "go.dev", "dl.google.com", "static.rust-lang.org",
		"archive.ubuntu.com", "security.ubuntu.com", "ports.ubuntu.com", "mirrors.edge.kernel.org",
		"packages.microsoft.com",
	}
}

// PackageHostsReserve is how many of a workspace's own list's entries are kept for
// PackageHosts when its package_managers is on (#1320): at least every one of them, with
// room for the list to grow, so a workspace admitted under one billet still fits the hosts a
// later billet adds at its start. A fixed number for the reason AgentHostsReserve is one.
const PackageHostsReserve = 40
