package main

import (
	"testing"
)

// A draft edited after it was posted is shown with the reply that is
// already there, and is never dropped without the user's word; a new
// reply is offered as any other.
func TestEditedDraftNotPostedTwice(t *testing.T) {
	posted := "Good catch. The retry loop now stops after five attempts and returns the last error, and there is a test for the case where the server never answers."
	edited := "Good catch, thanks. The retry loop now stops after five attempts and returns the last error, and there is a test for the case where the server never answers at all."
	fresh := "That is a separate problem: the timeout is read from the config once at start, so a change needs a restart. I opened a follow-up for it."
	if !sameSaid(posted, posted) || !sameSaid(posted, edited) {
		t.Error("an edited draft is not seen as what was posted")
	}
	if sameSaid(posted, fresh) || sameSaid("Done.", "Done, and tested.") {
		t.Error("another reply is taken for the one posted")
	}
	comments := []reviewComment{
		{ID: 1, Body: "This loop never ends when the server stays silent, which hangs the whole worker: please bound it."},
		{ID: 2, InReplyTo: 1, Body: posted},
		{ID: 3, InReplyTo: 1, Body: "Thanks, and the timeout?"},
	}
	comments[0].User.Login, comments[1].User.Login, comments[2].User.Login = "me", "me", "them"
	ds := []draft{
		{PR: "o/r#7", Thread: 1, Body: edited},
		{PR: "o/r#7", Thread: 1, Body: fresh},
		{PR: "o/r#7", Thread: 1, Body: posted},
		// A follow-up that repeats the user's own first comment is new.
		{PR: "o/r#7", Thread: 1, Body: "Still open in the new push: this loop never ends when the server stays silent, which hangs the whole worker: please bound it."},
		// Drafted against a reply in the thread, not its first comment.
		{PR: "o/r#7", Thread: 3, Body: fresh},
	}
	before := ds[4].key()
	annotate(ds, comments, "me")
	for i, like := range []bool{true, false, true, false, false} {
		if ds[i].Skip != "" {
			t.Errorf("draft %d is dropped without a question: %q", i, ds[i].Skip)
		}
		if (ds[i].Like != "") != like {
			t.Errorf("draft %d: shown as like what is there: %q", i, ds[i].Like)
		}
	}
	// Remembered as it was drafted, though it is posted to the thread's
	// first comment.
	if ds[4].Thread != 1 || ds[4].key() != before {
		t.Errorf("a draft against a reply: posted to %d, and its key changed", ds[4].Thread)
	}
}
