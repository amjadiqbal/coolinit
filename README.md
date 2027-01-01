# coolinit

Keep `terraform init` and `tofu init` from installing provider versions that were published too recently.

```console
$ coolinit run --min-age 150d -- terraform init
- Installing hashicorp/random v3.9.0...
- Installed hashicorp/random v3.9.0 (signed by HashiCorp)
coolinit: held back registry.terraform.io/hashicorp/random 3.9.1 (published 111d ago, old enough on 2027-02-08 15:17 UTC)
```

The example uses 150 days because that provider has no recent release. The default is 7 days.

Malicious releases are often found within days. Waiting a week before you install a new version gives other people time to find them. npm, pnpm and uv have a setting for this. Terraform and OpenTofu do not yet: see [hashicorp/terraform#38304](https://github.com/hashicorp/terraform/issues/38304) and [opentofu/opentofu#4950](https://github.com/opentofu/opentofu/issues/4950).

Renovate and Dependabot can delay their own update pull requests. They have no effect on a `terraform init` that someone runs by hand or in CI.

## Install

Download a binary for Linux, macOS or Windows from [Releases](https://github.com/amjadiqbal/coolinit/releases) and compare it with `SHA256SUMS`, or build it with Go 1.26 or later:

```bash
go install github.com/amjadiqbal/coolinit@latest
```

## Use it at init

Put `coolinit run --` in front of the command:

```bash
coolinit run -- terraform init
coolinit run --min-age 14d -- tofu init -upgrade
```

Versions that are too new disappear from the list the CLI chooses from, so it picks the newest one that is old enough. If none fits your constraints, init fails and coolinit names what it held back.

The lock file gets no special treatment. If it already names a version that is too new, init fails until that version is old enough or you allow it.

## Check a lock file in CI

```bash
coolinit check                       # reads .terraform.lock.hcl
coolinit check --json a/.terraform.lock.hcl b/.terraform.lock.hcl
```

```console
$ coolinit check --min-age 150d
TOO NEW  registry.terraform.io/hashicorp/random 3.9.1  published 2026-09-11 15:17 UTC (111d), old enough on 2027-02-08 15:17 UTC
1 checked, 1 refused (minimum age 150d)
```

| Exit code | `check` | `run` |
|---|---|---|
| 0 | everything is old enough | the command succeeded |
| 1 | something is too new, or has no known date | the command's own exit code |
| 2 | could not check, for example the registry is down | could not start; otherwise the command's own exit code |

## Settings

| Flag | Environment variable | Meaning |
|---|---|---|
| `--min-age 7d` | `COOLINIT_MIN_AGE` | Smallest accepted age: `7d`, `2w`, `36h`. Default `7d`. |
| `--allow hashicorp/aws@6.73.1` | `COOLINIT_ALLOW` (comma-separated) | Exempt a version. Repeat the flag for more. |

Use `--allow` when a security fix cannot wait. Prefer naming the exact version. `--allow hashicorp/aws` exempts every version of that provider and `--allow mycorp/*` a whole namespace. A short name covers both public registries.

## How it works

`coolinit run` starts a small proxy on `127.0.0.1` for as long as your command runs, and points the CLI at it with a temporary CLI config file. The proxy removes versions that are too new from the registry's list. Checksums, signatures and signing keys pass through unchanged, so **Terraform and OpenTofu still verify provider signatures themselves**. Packages are downloaded directly from the publisher, not through the proxy.

A network mirror could also hide versions, but providers installed from one are reported as `(unauthenticated)`: the CLI does not check their signatures.

Where the dates come from:

| Registry | Date used |
|---|---|
| registry.terraform.io | `published-at` from the registry's v2 API |
| registry.opentofu.org | `discovered`, the time the registry first saw the version |

OpenTofu's registry also has a `published` date, which coolinit does not use. It is the [date of the git tag](https://github.com/opentofu/registry/issues/6279), which can be days earlier than the release and is set by whoever makes the tag.

## Limits

- **A cooldown lowers risk. It does not prove that a release is safe.** A bad version nobody has noticed gets through once it is old enough.
- **Dates are trusted from the registry.** If the registry is wrong or compromised, so is the age.
- **No known date means refused**, unless you allow it.
- **Modules are not covered**, only providers. Modules install as usual.
- **Only the two public registries are supported.** Under `coolinit run`, providers from any other host, and from local plugin directories such as `~/.terraform.d/plugins`, are blocked. `--allow registry.example.com/mycorp/*` lets a host through with no age check.
- Signature checks are exactly as strict as without coolinit. OpenTofu, for example, installs a provider with a notice when its registry holds no signing key for it.
- `run` refuses to start if your CLI config has a `provider_installation` block, because mirrors and overrides set there would bypass the cooldown. `check` still works.
- It protects commands started through it. It cannot stop someone who runs `terraform init` directly or passes `-plugin-dir`, so use `check` in CI as well.
- OpenTofu's registry began recording dates on 2026-04-21 and gives that date to everything older. A minimum age that reaches back past it refuses every version there.
- The proxy relies on the `host` block in the CLI config, which both tools support but do not promote for everyday use. CI runs real inits with Terraform 1.5.7 and 1.17.3 and OpenTofu 1.8.0 and 1.13.14.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities as described in [SECURITY.md](SECURITY.md).

MIT licensed. Not affiliated with HashiCorp or the OpenTofu project. Terraform is a trademark of HashiCorp.
