# T3 Code compatibility

[T3 Code compatibility](../.github/workflows/t3-compatibility.yml) runs daily at
08:17 UTC and on manual dispatch. An empty tag checks the latest stable and
nightly releases independently. For a regression, enter the complete tag from
[T3 releases](https://github.com/pingdotgg/t3code/releases), such as
`v0.1.17` or `v0.1.18-nightly.20261222.6614`. Failures are reported in Actions
separately from Kilo Proxy's build and release checks.

Each runner verifies the GitHub asset URL, size and SHA-256 before reading the
macOS ARM64 ZIP or Linux AMD64 DEB. It extracts only the Electron archive and
unpacked client resources into a temporary directory. Kilo's Go tests inspect
the provider registry, prepare private settings for shared agents and synthetic
LiteLLM accounts for Codex and Claude,
build the private web runtime, and check the installer catalog for both
architectures on both platforms. A skipped or missing test fails the check.
These checks never install or launch T3, sign in, contact a model provider or
test live inference.

Managed updates also run a local check before activation. Kilo reads the
staged package, checks the selected providers and their isolation requirements,
and builds the private interface in memory. An incompatible package leaves
the current installation in place. This check cannot intercept an update made
outside Kilo. In that case select a compatible installation and prepare the
private workspace again.

## Reproduce locally

Use Go from `go.mod`, Python 3.9 or newer, curl and, on Linux, dpkg-deb.
Run from the repository root on the platform you want to check.

```sh
python3 scripts/check_t3_compatibility.py --channel stable --tag v0.1.17
python3 scripts/check_t3_compatibility.py --channel nightly
```

For a local replay, pass the saved GitHub release JSON object and matching
package together. This avoids requests to GitHub for T3. The Go dependencies
must already be cached to work offline.

```sh
python3 scripts/check_t3_compatibility.py --channel stable --tag v0.1.17 \
  --metadata "$DIR/release17.json" --archive "$DIR/T3-Code-0.1.17-arm64.zip" \
  --work-dir "$DIR"
python3 -m unittest discover -s scripts -p 'test_t3_compatibility.py'
```

On Linux use `T3-Code-0.1.17-amd64.deb` in the replay. Keep the failed tag,
asset digest and failing test name when investigating a change. Check whether
the failure occurred during download, installation catalog selection, provider
detection or private runtime preparation before updating compatibility rules.
