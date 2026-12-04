# Pinned ansible-lint requirements

The `ansible` CI jobs (GitHub `ci.yml`, GitLab `validate:ansible`) install
`requirements.txt` - never a bare package name. It is generated from
`requirements.in` (top-level packages only) and pins every package,
transitive ones included, with hashes (`pip install --require-hashes`:
a changed or swapped package fails the install). trivy scans it for known vulnerabilities on
every change and weekly (`security-scans.yml`). The platform tooling
itself is Go (`go/`, o11yctl) and needs none of this.

## Updating

Edit `requirements.in`, then regenerate `requirements.txt` with the same
Python version the jobs run on (`python:3.15.2-slim`) - a different
Python version can resolve to different pins:

```bash
cd ci/ansible-lint
docker run --rm -v "$PWD:/w" -w /w -u "$(id -u):$(id -g)" -e HOME=/tmp \
  python:3.15.2-slim sh -c '
    python3 -m venv /tmp/v && . /tmp/v/bin/activate &&
    pip install --quiet pip-tools &&
    pip-compile --quiet --strip-extras --upgrade --generate-hashes \
      --output-file requirements.txt requirements.in'
```

`--upgrade` moves every pin to its latest version; drop it to only
resolve what the `.in` change needs. Never edit `requirements.txt` by
hand.
