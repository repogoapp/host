package conformance_test

import (
	"testing"

	"github.com/repogoapp/host/internal/clientcontract"
	"github.com/repogoapp/host/internal/testhost"
)

const (
	swiftTypes = "../../../../swift/Packages/RemoteTransport/Sources/HostContract/HostAPI.swift"
	// The full app's own methods and events, in HostAppContract: the App Clip doesn't link it.
	swiftAppTypes = "../../../../swift/Packages/RemoteTransport/Sources/HostAppContract/HostAPI+App.swift"
)

// Explicit exports keep unrelated feature contracts out of the Clip, and the
// app's own methods and events are in HostAppContract, which the Clip doesn't link.
func TestSwiftTypesMatchRouter(t *testing.T) {
	testhost.SkipWithoutClient(t, "../../../../swift")
	specs := newHost(t).router.Specs()
	testhost.Golden(t, swiftTypes, []byte(clientcontract.Methods(specs)), *update, updateHint)
	testhost.Golden(t, swiftAppTypes, []byte(clientcontract.AppMethods(specs)), *update, updateHint)
}
