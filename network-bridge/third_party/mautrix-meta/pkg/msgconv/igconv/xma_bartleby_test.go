package igconv

import (
	"context"
	"testing"

	"go.mau.fi/mautrix-meta/pkg/instameow/slidetypes"
)

// Bartleby: a reel share names its author from the XMA header when it has no title.
func TestReelShareKeepsItsHeaderAuthor(t *testing.T) {
	mc := &MessageConverter{}
	reel := mc.wrapXMACaption(context.Background(), &slidetypes.XMAContent{
		HeaderTitleText: "chriscollins",
		TargetURL:       "https://www.instagram.com/reel/DgpvFxmRg34/?id=1_2",
	})
	if reel == nil || reel.Body != "**chriscollins**\n[https://www.instagram.com/reel/DgpvFxmRg34/](https://www.instagram.com/reel/DgpvFxmRg34/?id=1_2)" {
		t.Fatalf("reel body: %#v", reel)
	}
	post := mc.wrapXMACaption(context.Background(), &slidetypes.XMAContent{
		HeaderTitleText: "kswansky",
		TitleText:       "kswansky Olivia Dean",
		TargetURL:       "https://www.instagram.com/p/X/?igsh=1",
	})
	if post == nil || post.Body != "**kswansky Olivia Dean**\n[https://www.instagram.com/p/X/](https://www.instagram.com/p/X/?igsh=1)" {
		t.Fatalf("post body: %#v", post)
	}
}
