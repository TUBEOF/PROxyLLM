package server

import "testing"

// WithModelSync flips the opt-in: a server assembled with it runs the model
// import scheduler, one without does not.
func TestWithModelSync_FlipsTheOptIn(t *testing.T) {
	o := serverOptions{}
	if o.modelSync {
		t.Fatal("a fresh options object must not be opted in")
	}
	WithModelSync()(&o)
	if !o.modelSync {
		t.Error("WithModelSync must opt the server in")
	}
}
