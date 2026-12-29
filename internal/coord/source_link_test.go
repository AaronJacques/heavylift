package coord

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

const sourceRepo = "https://github.com/AaronJacques/heavylift"

// sourceLinkJS is a function of a dashboard's window that says what keeps a
// person from seeing and following its link to the source, or "" for nothing.
const sourceLinkJS = `((w) => {
  const d = w.document, link = d.getElementById('source-link');
  if (!link || !link.getClientRects().length) return 'not shown';
  const foot = link.closest('footer');
  if (link.textContent !== 'Source code' || foot.textContent.trim() !== 'Source code · AGPL-3.0') return 'says ' + foot.textContent;
  if (link.target !== '_blank' || link.rel !== 'noopener noreferrer') return 'opens in ' + link.target + ' as ' + link.rel;
  const wrap = d.querySelector('.wrap');
  if ([...wrap.children].filter(el => el.getClientRects().length).pop() !== foot) return 'not at the end of the page';
  // As light as it is, it must be readable on the page's own background.
  const light = (color) => {
    const [r, g, b] = color.match(/[\d.]+/g).slice(0, 3).map(v => v / 255).map(v => v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4);
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  const [hi, lo] = [light(w.getComputedStyle(link).color), light(w.getComputedStyle(d.body).backgroundColor)].sort((a, b) => b - a);
  if ((hi + 0.05) / (lo + 0.05) < 4.5) return 'contrast ' + (hi + 0.05) / (lo + 0.05);
  if (d.documentElement.scrollWidth > w.innerWidth) return 'the page scrolls sideways';
  const x = w.scrollX, y = w.scrollY;
  w.scrollTo(0, d.documentElement.scrollHeight);
  const r = link.getBoundingClientRect();
  const hidden = [[r.left + 2, r.top + 2], [r.right - 2, r.top + 2], [r.left + r.width / 2, r.top + r.height / 2], [r.left + 2, r.bottom - 2], [r.right - 2, r.bottom - 2]]
    .map(([px, py]) => d.elementFromPoint(px, py)).find(el => el !== link);
  w.scrollTo(x, y);
  if (hidden !== undefined) return 'covered by ' + (hidden ? hidden.outerHTML.slice(0, 80) : 'the edge of the window');
  return '';
})`

// The AGPL (section 13) has whoever runs a changed Takt offer its source to
// everyone who uses it over the network, so the page as served has the link,
// before any script ran and whatever the coordinator then says.
func TestTheDashboardOffersItsSource(t *testing.T) {
	c := dashQueue(t)
	ts := httptest.NewServer(c.WebHandler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	page, _, _ := strings.Cut(string(body), "<script>")
	if want := `href="` + sourceRepo + `" target="_blank" rel="noopener noreferrer">Source code</a> · AGPL-3.0`; !strings.Contains(page, want) {
		t.Errorf("the page as served has no %s", want)
	}
}

// A fleet with no machine yet and one at its first steps show the link too,
// and the Tab key reaches it. TestDashboardMobileNoHorizontalOverflow looks at
// it under a full fleet.
func TestANewFleetsDashboardOffersItsSource(t *testing.T) {
	open := realBrowser(t)
	empty, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(empty.Close)
	none := httptest.NewServer(empty.WebHandler())
	t.Cleanup(none.Close)
	_, one := oneMachineFleet(t)
	for _, fleet := range []struct{ name, url string }{{"no machine", none.URL}, {"one machine", one.URL}} {
		for _, width := range []int{390, 1280} {
			for _, theme := range []string{"light", "dark"} {
				at := fmt.Sprintf("%s at %dpx (%s)", fleet.name, width, theme)
				p := open(t, fleet.url+"/?nosse=1&theme="+theme, width)
				if got := p.js(sourceLinkJS + `(window)`); got != "" {
					t.Errorf("%s: the link to the source: %v", at, got)
				}
				// The event log's summary is the last stop before it.
				p.js(`document.querySelector('#log-panel').open = false; document.querySelector('#log-panel > summary').focus()`)
				p.key("Tab", 9)
				if got := p.js(`document.activeElement.id + ' ' + getComputedStyle(document.activeElement).outlineStyle`); got != "source-link solid" {
					t.Errorf("%s: Tab after the event log is on %q, want the link with its outline", at, got)
				}
			}
		}
	}
}

// A build that names its commit offers that commit's source, any other the
// repository: a release, a development build and a coordinator that says none.
func TestTheSourceLinkNamesTheBuildsCommit(t *testing.T) {
	open := realBrowser(t)
	_, ts := oneMachineFleet(t)
	version := model.BuildVersion
	t.Cleanup(func() { model.BuildVersion = version })
	for _, c := range []struct{ version, want string }{
		{"0.4.0+1a2b3c4d", sourceRepo + "/tree/1a2b3c4d"},
		{"0.4.0", sourceRepo},
		{"0.1.0-dev", sourceRepo},
		{"0.4.0+1a2b3c4d-update", sourceRepo},
		{"", sourceRepo},
	} {
		model.BuildVersion = c.version
		p := open(t, ts.URL+"/?nosse=1", 1280)
		if got := p.js(`document.getElementById('source-link').href`); got != c.want {
			t.Errorf("version %q links to %v, want %s", c.version, got, c.want)
		}
	}
	// A page left open follows its coordinator from build to build, and back to
	// the repository.
	p := open(t, ts.URL+"/?nosse=1", 1280)
	for _, c := range []struct{ version, want string }{
		{"0.4.0+aaaaaaaa", sourceRepo + "/tree/aaaaaaaa"},
		{"0.4.0+bbbbbbbb", sourceRepo + "/tree/bbbbbbbb"},
		{"0.5.0", sourceRepo},
	} {
		if got := p.js(fmt.Sprintf(`render(Object.assign({}, lastStatus, { coordinator_version: %q })); document.getElementById('source-link').href`, c.version)); got != c.want {
			t.Errorf("an open page told of version %q links to %v, want %s", c.version, got, c.want)
		}
	}
}
