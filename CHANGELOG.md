# Changelog

## 0.1.1 (2027-01-01)

Fixes how `coolinit run` passes signals on, on Linux and macOS.

- An interrupt (SIGINT) sent only to coolinit, for example by a supervisor, now stops the command. Before, it was ignored.
- A SIGTERM or SIGHUP sent to the whole process group now reaches the command once. Before, it arrived twice. Terraform and OpenTofu can take that as an order to stop at once, and a forced stop during `apply` can lose state.
- Ctrl-C in a terminal was not affected. Pressing it again still forces a stop.
- The README says what happens when a registry has no signing key for a provider.

## 0.1.0 (2027-01-01)

First release.

- `coolinit run` enforces a minimum provider age during `terraform init` and `tofu init`, and keeps their signature checks.
- `coolinit check` reports the age of each provider in `.terraform.lock.hcl`, as text or JSON.
- Exceptions for a namespace, a provider or a single version.
