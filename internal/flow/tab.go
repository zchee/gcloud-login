package flow

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"github.com/zchee/gcloud-auth-automation/internal/chrome"
	"github.com/zchee/gcloud-auth-automation/internal/diag"
)

const (
	createTimeout = 10 * time.Second
	attachTimeout = 15 * time.Second
	callTimeout   = 5 * time.Second
)

// CreateTab opens a new tab at rawURL with Target.createTarget on the browser
// connection bctx, so that the tab is loaded with the URL and never navigated
// by the program afterwards. bctx must already have run a browser-level call.
//
// answered reports whether Chrome answered the request. An error with
// answered true means that Chrome created no tab. An error with answered
// false means that the answer was lost or the wait was cancelled: the request
// may have reached Chrome, so a tab may exist.
func CreateTab(ctx, bctx context.Context, rawURL string) (id target.ID, answered bool, err error) {
	cctx, cancel := linked(ctx, bctx, createTimeout)
	defer cancel()
	res, err := chromedp.CallBrowser(cctx, target.CreateTarget, target.CreateTargetParams{URL: rawURL})
	if err != nil {
		if refused(err) {
			return "", true, diag.Wrap("Chrome refused to create the tab", err)
		}
		return "", false, diag.Wrap("no answer from Chrome to creating the tab", err)
	}
	if res.TargetID == "" {
		return "", true, diag.Wrap("Chrome created no tab", nil)
	}
	return res.TargetID, true, nil
}

// refused reports whether err holds the browser's own error answer to a
// protocol command.
func refused(err error) bool {
	_, ok := errors.AsType[*cdproto.Error](err)
	return ok
}

// ActivateTab brings the tab id to the front through the browser connection,
// for a tab the program could not attach to.
func ActivateTab(ctx, bctx context.Context, id target.ID) error {
	cctx, cancel := linked(ctx, bctx, callTimeout)
	defer cancel()
	if _, err := chromedp.CallBrowser(cctx, target.ActivateTarget, target.ActivateTargetParams{TargetID: id}); err != nil {
		return diag.Wrap("cannot bring the tab to the front", err)
	}
	return nil
}

// Tab is an attached tab that this run created.
type Tab struct {
	bctx   context.Context
	id     target.ID
	ctx    context.Context
	cancel context.CancelFunc
}

// AttachTab attaches to the tab id with the Runtime domain disabled, so that
// the page cannot see the console work that Runtime.enable causes, and with
// detach-on-cancel, so that Detach leaves the tab open.
func AttachTab(ctx, bctx context.Context, id target.ID) (*Tab, error) {
	tctx, tcancel := chromedp.NewContext(bctx, chromedp.WithTargetID(id), chromedp.WithRuntimeDisabled(), chromedp.WithDetachOnCancel())
	// The first Run binds the tab to tctx, so it runs on tctx itself and only
	// the wait is bounded.
	wctx, cancel := context.WithTimeout(ctx, attachTimeout)
	defer cancel()
	if _, err := chrome.Within(wctx, func() (struct{}, error) { return struct{}{}, chromedp.Do(tctx) }); err != nil {
		tcancel()
		return nil, diag.Wrap("cannot attach to the tab", err)
	}
	return &Tab{bctx: bctx, id: id, ctx: tctx, cancel: tcancel}, nil
}

// ID returns the target id of the tab.
func (t *Tab) ID() target.ID {
	return t.id
}

// Detach ends the session with the tab and leaves the tab open.
func (t *Tab) Detach() {
	t.cancel()
}

// URL reads the tab URL with Target.getTargetInfo on the browser connection.
// It runs nothing in the page. The URL is the address the browser shows for
// the tab, which is not always that of the document in it: while a navigation
// that the browser started is pending, such as the first load of a new tab,
// it is already the new address, and after a script of the page started a
// navigation it can still be the old address while the main frame that
// Page.getFrameTree reports already has the new one.
func (t *Tab) URL(ctx context.Context) (*url.URL, error) {
	cctx, cancel := linked(ctx, t.bctx, callTimeout)
	defer cancel()
	res, err := chromedp.CallBrowser(cctx, target.GetTargetInfo, target.GetTargetInfoParams{TargetID: t.id})
	if err != nil {
		return nil, diag.Wrap("cannot read the tab state", err)
	}
	if res.TargetInfo == nil || res.TargetInfo.TargetID != t.id || res.TargetInfo.Type != "page" {
		return nil, diag.Wrap("the tab is no longer the one this run created", nil)
	}
	u, err := url.Parse(res.TargetInfo.URL)
	if err != nil {
		return nil, diag.Wrap("the tab URL does not parse", err)
	}
	return u, nil
}

// Listed reports whether the tab is in the browser's list of targets. An
// error means that the list could not be read.
func (t *Tab) Listed(ctx context.Context) (bool, error) {
	cctx, cancel := linked(ctx, t.bctx, callTimeout)
	defer cancel()
	res, err := chromedp.CallBrowser(cctx, target.GetTargets, target.GetTargetsParams{})
	if err != nil {
		return false, diag.Wrap("cannot list the tabs", err)
	}
	for _, info := range res.TargetInfos {
		if info != nil && info.TargetID == t.id {
			return true, nil
		}
	}
	return false, nil
}

// BringToFront makes the tab the active one.
func (t *Tab) BringToFront(ctx context.Context) error {
	cctx, cancel := linked(ctx, t.ctx, callTimeout)
	defer cancel()
	err := chromedp.Do(cctx, chromedp.Func(func(ctx context.Context, tt *chromedp.Target) error {
		_, err := cdp.Call(ctx, tt, page.BringToFront, cdp.Empty{})
		return err
	}))
	if err != nil {
		return diag.Wrap("cannot bring the tab to the front", err)
	}
	return nil
}

// linked returns a child of base, a chromedp context that already ran its
// first call, that ends after d or when ctx ends, whichever comes first.
// chromedp takes the connection from base and the deadline from the child.
func linked(ctx, base context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	c, cancel := context.WithTimeout(base, d)
	stop := context.AfterFunc(ctx, cancel)
	return c, func() {
		stop()
		cancel()
	}
}

// interrupted reports whether err comes from a context that was cancelled or
// ran out of time.
func interrupted(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
