package ai

import (
	"testing"

	"solar-planner/internal/dbtest"
)

func TestRunningReviewCanBeRead(t *testing.T) {
	st, err := NewStore(dbtest.New(t))
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.Start("deepseek", "deepseek-chat")
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || r.Status != "running" || r.Provider != "deepseek" {
		t.Fatalf("running review = %+v", r)
	}
	if err := st.Finish(id, &Suggestion{Summary: "ok"}, nil); err != nil {
		t.Fatal(err)
	}
	r, err = st.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Summary != "ok" || r.Suggestion == nil {
		t.Fatalf("finished review = %+v", r)
	}
}
