package main

import (
	"testing"
)

// 审批判断“沿用研究模型”（AP2）：未保存模型配置时读到空配置（判断模型 ready=false）；保存后每次现读当前启用档。
func TestResearchModelReaderReadsActiveProfile(t *testing.T) {
	store := newModelConfigStore(t.TempDir())
	read := researchModelReader(store)
	config, err := read(t.Context(), "")
	if err != nil || config.Model != "" || config.APIKey != "" {
		t.Fatalf("empty store = %+v %v", config, err)
	}
	const key = "judge-reader-synthetic-key"
	input := modelTestConfig("http://127.0.0.1:1/judge-not-running/v1", key)
	prepared, err := store.PrepareDistributeConfig(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitDistributeConfig(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	config, err = read(t.Context(), "")
	if err != nil || config.Model != "h4a-config-a" || config.APIKey != key || config.Provider != "openai" || config.BaseURL != "http://127.0.0.1:1/judge-not-running/v1" {
		t.Fatalf("active profile = %+v %v", config.Model, err)
	}
	input.Llm.ActiveProfile = "local-b"
	if prepared, err = store.PrepareDistributeConfig(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitDistributeConfig(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	if config, err = read(t.Context(), ""); err != nil || config.Model != "h4a-config-b" {
		t.Fatalf("switched profile = %+v %v", config.Model, err)
	}
}
