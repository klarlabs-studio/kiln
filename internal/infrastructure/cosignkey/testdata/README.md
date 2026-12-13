# Test fixtures: not secrets

`test-only-cosign.key` and `.pub` were written by `cosign generate-key-pair`
(v3.1.6) with an empty password, for these tests only. They sign nothing.
