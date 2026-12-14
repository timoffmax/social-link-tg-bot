package app

import (
	"errors"
	"fmt"
	"testing"

	"github.com/timoffmax/social-link-bot/model/api/response"
	"github.com/timoffmax/social-link-bot/services"
)

func TestReplyThreadsUnavailableExplainsAnUnavailablePost(t *testing.T) {
	recorder := startTestBotAPI(t, false)
	downloadErr := fmt.Errorf("all extraction methods failed for a post: %w", services.ErrThreadsPostUnavailable)
	origMessage := &response.TgMessage{MessageId: 7}
	origChat := &response.TgChat{Id: -100}

	isSent := replyThreadsUnavailable(downloadErr, origMessage, origChat)

	if (isSent == false) || (len(recorder.calls) != 1) || (recorder.calls[0].method != "sendMessage") {
		t.Fatalf("got sent=%v, calls %+v", isSent, recorder.calls)
	}

	if recorder.calls[0].body["text"] != services.ThreadsUnavailableMessage {
		t.Fatalf("got text %v", recorder.calls[0].body["text"])
	}
}

func TestReplyThreadsUnavailableSkipsOtherErrors(t *testing.T) {
	recorder := startTestBotAPI(t, false)
	origMessage := &response.TgMessage{MessageId: 7}
	origChat := &response.TgChat{Id: -100}

	isSent := replyThreadsUnavailable(errors.New("timeout"), origMessage, origChat)

	if (isSent == true) || (len(recorder.calls) != 0) {
		t.Fatalf("got sent=%v, calls %+v", isSent, recorder.calls)
	}
}
