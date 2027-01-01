# Releasing ShareBridge

ShareBridge uses Semantic Versioning tags in the form `vX.Y.Z`. A release covers the product as a whole; transport, envelope, configuration-schema, and upstream API compatibility versions remain independent.

## 1. Prepare the version

1. Choose the next `vX.Y.Z` version.
2. Move curated user-visible entries from `Unreleased` into a dated changelog section.
3. Confirm compatibility notes and deployment requirements.
4. Ensure the tagged tree contains the updated README, changelog, and this checklist.

## 2. Verify the release candidate

Run the full gate before every release, including hotfixes. Use the exact candidate commit. Keep downloaded files, share links and results outside the repository. Use `make test-release-local` for development without staging. A local-only pass does not qualify a release.

### Prepare an isolated run

Use a clean checkout of the exact candidate. Keep the printed directory for subsequent commands.

```sh
git rev-parse HEAD
git status --short
export RELEASE_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sharebridge-release.XXXXXXXX")"
echo "$RELEASE_DIR"
python3 scripts/test_release.py template
cp docs/design/retro-theme.png docs/design/sharebridge-paper.png "$RELEASE_DIR/originals/"
ffmpeg -f lavfi -i "testsrc2=size=1280x720:rate=30:duration=20,noise=alls=100:allf=t" \
  -c:v libx264 -preset ultrafast -pix_fmt yuv420p -b:v 60M -minrate 60M -maxrate 60M -bufsize 60M \
  "$RELEASE_DIR/originals/large-video.mp4"
ls -l "$RELEASE_DIR/originals/"
```

Confirm the video is larger than 100 MiB (104857600 bytes). Mobile Safari downloads anything that size or larger through a separate streaming path, which the two images alone never reach.

Use a staging gateway and signaling/web server built from that SHA. Verify their revisions before testing. Use the full-SHA image tag for the gateway container, and `go version -m <binary>` for a binary built from the checkout (`vcs.revision` must match and `vcs.modified` must be `false`). Use a second LAN host for the gateway so discovery crosses machines. Keep default browser privacy settings and UDP pacing enabled. Use HTTPS and a disposable test account. OAuth provider sign-in is optional.

Prepare an OpenCloud file share for `retro-theme.png` and a downloadable Immich album containing all three originals with filenames intact. Use dedicated staging shares for Direct and Relay, or switch only the test shares between modes and reconnect. In the gateway, confirm Direct allows WebRTC and Relay forces relay-only. Keep private URLs and credentials out of reports. If staging is unavailable, run `make test-release-local` and report the matrix as blocked.

### Exercise every generated row

Drive the actual browser named in each row of `$RELEASE_DIR/results.json`. Use installed Chrome, Firefox and Safari on desktop, Safari on an iPhone simulator or device, and Chrome on an Android emulator or device. Never substitute a viewport preset, another engine or the Chrome loopback benchmark. Enter the browser and OS versions in `version`. Edit the generated JSON as you go and keep the generated paths.

1. Start a new connection to the file share. Wait for content and a **visible** connection badge. The hidden badge defaults to Direct. Record the observed transport in `file.transport` as `direct` or `relay`. A fallback fails a Direct row. For relay-only, verify the gateway skipped WebRTC for that session. Relay preparation alone proves neither mode.
2. Download the original. Confirm completion in the browser download manager and save the actual bytes at the row's file path. Set `file.complete` only after the browser finishes.
3. Open the album in a fresh connection. Independently record `album.transport`. Confirm all three thumbnails load, open a full preview and navigate to the other image before setting `gallery_preview`.
4. Choose **Download all**. Wait for both **Download Complete** and the browser's completed download. Preserve the original ZIP at the row's album path, then set `album.complete`. On Safari disable automatic archive extraction in the test profile if needed. On iOS check the Downloads sheet and export the completed file from Files or the simulator's Safari Downloads container. On Android check Chrome's Downloads page and copy the file with `adb pull /sdcard/Download/<name>`. Delete it from the device before the next row, because Chrome renames a repeated download.
5. Keep each download separate. Never copy the source fixture or another row's result into a download path. Record failures and continue independent checks. Leave unverified fields unset.

### Decide whether to release

Use Python 3.10+, Go, Node.js, npm and Chrome. The local suite runs the release validator tests, Go tests and race checks, vet, builds, web tests and Chrome password and loopback tests. Run `python3 scripts/test_release.py evidence` to check downloads alone before the full run.

```sh
make test-release RELEASE_DIR="$RELEASE_DIR"
```

Report the SHA, each browser and mode, file and ZIP results, blockers and optional OAuth coverage. The command runs the local suites and checks the recorded observations and saved bytes. It does not provision staging or drive devices. Require exit code zero and a complete observed matrix. Recheck HEAD and the clean tree immediately before tagging. Start a fresh run if the candidate changes.

## 3. Publish the tag and GitHub Release

Create an annotated tag from the verified `main` commit. Start the GitHub Release notes with a short `### TL;DR` bullet list (3–5 highlights and any breaking upgrade action) above the dated changelog section, and use full GitHub URLs for any file links inside the release notes:

```bash
git push origin main
git tag -a vX.Y.Z -m "ShareBridge vX.Y.Z"
git push origin vX.Y.Z
gh run list --workflow gateway-container.yml --limit 5
gh release create vX.Y.Z --title "ShareBridge vX.Y.Z" --notes-file /path/to/release-notes.md
```

Confirm that the Gateway Container workflow succeeds and that GHCR contains both `ghcr.io/camr0/sharebridge-gateway:vX.Y.Z` and the immutable full-commit-SHA tag.

## 4. Deploy and smoke-test production

Redeploy the signaling server with its established operator script:

```bash
cd signaling-server
./redeploy.sh
```

Deploy the `sharebridge-gateway` container using the operator's established self-hosting platform, then monitor the deployment through completion. Never store deployment credentials or other secrets in this repository.

Verify all of the following:

- the gateway container is healthy, connects to signaling, and re-registers shares;
- the private gateway dashboard responds;
- a representative OpenCloud share loads and downloads correctly;
- a representative large Immich gallery initially renders 120 items and expands progressively;
- bounded signaling-server and gateway logs contain no new errors.

## 5. Roll back

For the signaling server, check out the prior source tag and rerun the established server deployment procedure. For the gateway, temporarily pin the prior immutable full-SHA GHCR tag and redeploy it through the established container platform. Repeat the production smoke tests after either rollback and document why it was required.
