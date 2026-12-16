package ops

import (
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// witness: internal/ops/mate_copy_checkout.go | if err != nil || len(body) != size { → if err != nil {
// witness: internal/ops/mate_copy_checkout.go | if err != nil || size > copyLinksMax || len(rest) != 2 { → if err != nil || len(rest) != 2 {
// witness: internal/ops/mate_copy_checkout.go | checkout := mate.CopyCheckout{Commit: head, Dirty: dirty, ReadAt: at.UTC().Format(time.RFC3339Nano)} → checkout := mate.CopyCheckout{Commit: head, Dirty: !dirty, ReadAt: at.UTC().Format(time.RFC3339Nano)}
func TestCopyCheckout_CCRead_ACheckoutReadsItsCommitAndPageFileApart(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("a", 40)
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	text := "{\"service\":\"app\",\"page\":\"store\",\"purpose\":\"app\",\"path\":\"/\"}\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	checkout := "checkout-head:" + head + "\ncheckout-branch:feature/cart\ncheckout-clean\n"
	for _, tc := range []struct {
		name, out  string
		dirty      bool
		links      *string
		unread     bool
		wantBranch string
	}{
		{name: "no page file", out: checkout + "links-none\n", wantBranch: "feature/cart"},
		{name: "a page file", out: checkout + "links-size:" + strconv.Itoa(len(text)) + "\n" + encoded + "\n", links: &text, wantBranch: "feature/cart"},
		{name: "a dirty checkout", out: strings.Replace(checkout, "checkout-clean", "checkout-dirty", 1) + "links-none\n", dirty: true, wantBranch: "feature/cart"},
		{name: "a page file over its bound", out: checkout + "links-size:70000\n" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 70000))) + "\n", unread: true, wantBranch: "feature/cart"},
		{name: "a page file cut short", out: checkout + "links-size:" + strconv.Itoa(len(text)+1) + "\n" + encoded + "\n", unread: true, wantBranch: "feature/cart"},
		{name: "a page file that could not be read", out: checkout + "links-unread\n", unread: true, wantBranch: "feature/cart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, branch, err := parseCopyCheckout(tc.out, at)
			if err != nil {
				t.Fatal(err)
			}
			sameLinks := (got.Links == nil) == (tc.links == nil) && (got.Links == nil || *got.Links == *tc.links)
			if got.Commit != head || got.Dirty != tc.dirty || !sameLinks || got.LinksUnread != tc.unread || got.ReadAt != "2026-12-16T09:00:00Z" || branch != tc.wantBranch {
				t.Errorf("checkout = %+v on %q, want commit %s, dirty %v, links %v, unread %v at 09:00 UTC", got, branch, head, tc.dirty, tc.links != nil, tc.unread)
			}
		})
	}
	if _, _, err := parseCopyCheckout("checkout-head:nonsense\ncheckout-branch:x\ncheckout-clean\nlinks-none\n", at); !errors.Is(err, errInvalidEditHead) {
		t.Errorf("a head that is no commit read as %v, want the checkout unread", err)
	}
}
