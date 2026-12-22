package mcp

import (
	"context"
	"encoding/json"
	"testing"
)

func TestListChatsNeedsNoDaemon(t *testing.T) {
	s := &Server{Open: notRunning}
	if res := runChats(context.Background(), s, json.RawMessage(`{}`), nil); !res.IsError {
		t.Fatalf("a server that cannot list chats must say so: %+v", res)
	}
	s.Chats = func(context.Context) (json.RawMessage, int, error) {
		return json.RawMessage(`{"schema":1,"chats":[{"id":"pid:1","inHv":false}]}`), 1, nil
	}
	res := runChats(context.Background(), s, json.RawMessage(`{}`), nil)
	b, err := json.Marshal(res.StructuredContent)
	if res.IsError || err != nil || string(b) != `{"schema":1,"chats":[{"id":"pid:1","inHv":false}]}` {
		t.Fatalf("res = %+v, %s, %v", res, b, err)
	}
}
