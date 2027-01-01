# Contributing

Bug reports and pull requests are welcome. For a new feature, open an issue first so we can agree on the shape.

Run the tests with:

```bash
go test ./...
```

The end-to-end tests run the real `terraform` and `tofu` binaries against a fake registry on your machine. They are skipped for a tool that is not on your `PATH`. Set `COOLINIT_E2E=require` to fail instead.

Changes that affect what gets blocked need a test that fails without the change. When in doubt, coolinit should refuse and explain why.
