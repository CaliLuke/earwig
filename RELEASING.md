# Releasing Earwig

Earwig releases are native bundles containing the Go daemon and a compiled
Claude reader. Linux builds use the target architecture. The Intel Mac runner
builds both Mac archives with Go and Bun. Packaging checks both Mach-O
architectures and ad hoc signatures. GitHub Actions publishes checksums,
provenance attestations and the Homebrew formula.

## One-time repository setup

Earwig is distributed under the MIT License. Release archives include the
repository's `LICENSE` file.

Add a write-enabled deploy key to `CaliLuke/homebrew-tap`, then add its private
key to `CaliLuke/earwig` as an Actions secret named
`HOMEBREW_TAP_DEPLOY_KEY`. The release fails if this secret is unavailable so
the GitHub release and Homebrew tap cannot silently drift apart.

## Release checklist

1. Run `./scripts/verify`, `./scripts/verify-security`,
   `./scripts/verify-live`, and `./scripts/verify-distribution`.
2. Confirm the working tree is clean and the release commit is on `main`.
3. Create and push a semantic-version tag, for example:

   ```sh
   version=v0.1.17
   git tag -s "$version" -m "Earwig $version"
   git push origin "$version"
   ```

4. Wait for the Release workflow to finish. Verify four archives, individual
   checksum files, `checksums.txt`, `earwig.rb`, and attestations are attached.
5. On an Apple Silicon Mac, test the downloaded release archive and its
   adjacent checksum file. Use the directory containing both files and confirm
   the result says `VERIFY-DISTRIBUTION PASS (darwin/arm64)`.

   ```sh
   ./scripts/verify-distribution "$version" /path/to/assets
   ```

6. Install from the tap on a clean machine and run `earwig doctor`:

   ```sh
   brew install caliluke/tap/earwig
   earwig doctor
   brew services start earwig
   ```

The workflow uses immutable commit pins for third-party Actions. Update the
pin and its adjacent version comment together.
