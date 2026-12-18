# Remote Desktop audio stress test

Use a dedicated Mac with macOS 14.2 or later. The test creates real
muting taps and plays silence through the mic helper. It can freeze Mac
audio and Screen Sharing. Keep local access to the Mac. If audio hangs,
run `sudo killall -9 coreaudiod` in Terminal on that Mac to restart audio
for all apps. The test never runs that command.

Build from the host module root on an Apple Silicon Mac with Go and the
macOS SDK. Set the deployment target so a newer SDK doesn't require the
test Mac to run the same macOS version.

```sh
export MACOSX_DEPLOYMENT_TARGET=14.2
export CGO_CFLAGS="-O2 -g -mmacosx-version-min=14.2"
export CGO_LDFLAGS="-O2 -g -mmacosx-version-min=14.2"
go test -c -tags audiostress -o audiostress ./internal/screens
```

Copy just `audiostress` to another Mac of the same architecture. Both
helpers are built into it. The test Mac needs neither Go nor a RepoGo
host installation. Allow system audio recording when prompted. Run in
Terminal with no other audio capture in progress. Press Ctrl-C to stop
early. Interrupt, termination and terminal hangup tell the parent to
close the helper pipes and wait for teardown.

```sh
chmod +x ./audiostress
./audiostress -test.run '^TestAudioStress$' -test.v \
  -test.timeout=3m -audio-duration=2m \
  -audio-listeners=4 -audio-force-tap
```

- `-audio-duration` defaults to one minute. Allow at least 30 extra
  seconds in `-test.timeout` for teardown.
- `-audio-listeners` defaults to four simulated phones. They connect,
  disconnect and reconnect at random intervals of 100 to 500 ms.
- `-audio-force-tap` makes the mic use a public aggregate and a muted
  process tap. Omit it for the normal path, which uses the RepoGo Mic
  feed if installed. A feed start creates no mic tap.

The first tap tries to capture a short macOS Glass sound played by
`afplay`. It may be audible if muting fails. A first-time recording
prompt needs someone at the Mac's graphical session. SSH alone can't
approve it. A grant to Terminal may not cover a launch over SSH.

Look for `Verified non-silent system audio.` followed by a passing
`TestAudioStress`. Permission denial can cause a startup error, a
timeout, or silence. The test fails on all three. Silence produces
`No non-silent system audio captured.` and can also mean there's no
working output device.

The test skips when it finds a running audio or mic helper. It probes
the default output every second and stops on failure. Check the summary
for repeated sound tap starts and the counts of mic taps and feed starts.
A skipped test provides no stress coverage.
