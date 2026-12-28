package device

import (
	"encoding/hex"
	"testing"
)

// The same vector as WatchTransportTests in the iOS client's RemoteTransport.
func TestCallMessageBytes(t *testing.T) {
	msg, err := CallMessage("host", "watch", 1_800_000_000_000, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	const want = "7265706f676f2d63616c6c2d7631" + "0004686f7374" + "00057761746368" + "000001a3185c5000" +
		"44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
	if got := hex.EncodeToString(msg); got != want {
		t.Fatalf("message = %s", got)
	}
}
