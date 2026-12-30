package main

import "testing"

func TestRegistryNamesInProof(t *testing.T) {
	var jobs []job
	for _, id := range []string{"text-24gb", "qwen3.8-27b-q6"} {
		j, ok := parseJob(object{"job_id": "j", "model_id": id, "miner_id": "m"})
		if !ok || j.model != id {
			t.Fatalf("model %q read as %q", id, j.model)
		}
		jobs = append(jobs, j)
	}
	got := transparency(jobs, nil, false, 1, 0, false)["requests_by_model"]
	top := got.(object)["top"].([]object)
	if len(top) != 2 || top[0]["id"] != "qwen3.8-27b-q6" || top[1]["id"] != "text-24gb" || top[0]["count"] != 1 || top[1]["count"] != 1 {
		t.Fatal(got)
	}
}
