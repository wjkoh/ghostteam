package persona

import (
	"testing"
)

func FuzzParseVoteJSON(f *testing.F) {
	f.Add(`{"score":0.92,"verdict":"approve","findings":"Clean."}`)
	f.Add("```json\n{\"score\":1.5,\"veto\":true,\"critique\":\"Leaked key\"}\n```")
	f.Add(`{"score":-0.4,"verdict":"unknown","findings":""}`)
	f.Add(`not json`)
	f.Add(``)

	sp := Spec{ID: "architect_security", DisplayName: "Architect and Security", Blocking: true, HardVetoCap: true}
	f.Fuzz(func(t *testing.T, raw string) {
		v, err := ParseVoteJSON(sp, raw)
		if err != nil {
			return
		}
		if v.Score < 0 || v.Score > 1 {
			t.Fatalf("score out of [0,1] bounds: %f", v.Score)
		}
		out := EvaluateQuorum([]Spec{sp}, []Vote{v}, QuorumPolicy{MinPassScore: 0.80, MaxFixRounds: 1})
		if out.MinScore < 0 || out.MinScore > 1 || out.AvgScore < 0 || out.AvgScore > 1 {
			t.Fatalf("quorum scores out of bounds: min=%f avg=%f", out.MinScore, out.AvgScore)
		}
	})
}
