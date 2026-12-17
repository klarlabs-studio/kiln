# Test fixtures: not secrets

`test-only-identity-*.txt` are age identities generated for these tests and
protect nothing else. `sops-*.json` were written by the sops CLI (3.13.3) from
`plain.txt`, which is a placeholder, not a key:

    sops encrypt --age "$(age-keygen -y test-only-identity-x25519.txt)" \
      --input-type binary --output-type json plain.txt > sops-x25519.json
