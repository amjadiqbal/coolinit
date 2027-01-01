# Changelog

## 0.1.0 (2027-01-01)

First release.

- `coolinit run` enforces a minimum provider age during `terraform init` and `tofu init`, and keeps their signature checks.
- `coolinit check` reports the age of each provider in `.terraform.lock.hcl`, as text or JSON.
- Exceptions for a namespace, a provider or a single version.
