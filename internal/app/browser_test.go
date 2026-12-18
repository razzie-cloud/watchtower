package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/config"
	"github.com/razzie-cloud/watchtower/internal/store"
	"github.com/razzie-cloud/watchtower/tests/browser"
)

func TestBrowser(t *testing.T) {
	if os.Getenv("CHROMIUM_EXECUTABLE_PATH") == "" {
		t.Skip("set CHROMIUM_EXECUTABLE_PATH")
	}
	for _, lang := range []string{"en", "hu"} {
		t.Run(lang, func(t *testing.T) {
			db := testDB(t)
			s := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) { return response(`{"version":"<img src=x>"}`) }))
			o := uuid.New()
			m := sample()
			m.Frequency = 60
			id, e := s.Change(t.Context(), o, uuid.Nil, "create", m, false)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = db.Exec(`INSERT INTO notifications(owner,monitor,id,run,step,created,seen)
 SELECT $1,$2,gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),now()-i*interval '1 day',i=14 FROM generate_series(1,14) i`, o, id); e != nil {
				t.Fatal(e)
			}
			signer := newTestSigner(t, testOrigin)
			signer.admin = true
			bot := newBot()
			s.Telegram = bot.service(t, db)
			handler, e := NewWithEligibility(config.Config{TelegramEnabled: true, Origin: testOrigin, LandingOrigin: "https://home.example", SchedulingEnabled: true},
				s, signer.verifier, nil, func(context.Context, uuid.UUID) (bool, error) { return true, nil })
			if e != nil {
				t.Fatal(e)
			}
			b := browser.Start(func(req browser.Request) browser.Response {
				if !strings.HasPrefix(req.URL, testOrigin+"/") {
					t.Errorf("external request")
					return browser.Response{Status: 403}
				}
				r := httptest.NewRequest(req.Method, req.URL, strings.NewReader(req.PostData))
				for k, v := range req.Headers {
					r.Header.Set(k, v)
				}
				r.Header.Set("Accept-Language", lang)
				signer.sign(r, testOrigin, o)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				headers := map[string]string{}
				for k, v := range w.Header() {
					if len(v) > 0 && k != "Content-Type" {
						headers[k] = v[0]
					}
				}
				if w.Code >= 400 {
					t.Errorf("%s %s %d %s", req.Method, r.URL.Path, w.Code, w.Body.String())
				}
				return browser.Response{Status: w.Code, Type: w.Header().Get("Content-Type"), Body: w.Body.Bytes(), Headers: headers}
			})
			defer b.Close()
			b.Call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.cspErrors=[];addEventListener('securitypolicyviolation',e=>cspErrors.push(e.violatedDirective));`})
			b.Viewport(390, 1000)
			b.Navigate(testOrigin + "/notifications")
			b.Run(`await wait(()=>document.querySelector('[data-ready=yes]'));
 const header=el('header');
 assert(!document.querySelector('#telegram-token'),'no bot form in inbox');
 el('.tabs a[href="/admin/telegram"]').click();
 await wait(()=>location.pathname==='/admin/telegram'&&document.querySelector('#telegram-token'));
 assert(header===el('header'),'stable admin navigation');
 el('#telegram-token').value='` + fakeToken + `';el('[data-telegram=configure]').click();
 await wait(()=>document.querySelector('[data-telegram=remove]'));
 assert(!el('#telegram-token').value&&el('#telegram').textContent.includes('@ExampleBot'),'verified bot');
 el('a[href="/notifications"]').click();
 await wait(()=>document.querySelector('#telegram-open'));
 assert(!el('#telegram-dialog').open,'dialog starts closed');
 el('#telegram-open').click();
 assert(el('#telegram-dialog').open,'connect dialog');
 await wait(()=>el('#telegram-command').value);
 const first=el('#telegram-command').value;
 el('#telegram-close').click();el('#telegram-open').click();
 assert(el('#telegram-command').value===first&&!el('main').hasAttribute('aria-busy'),'reopen preserves link');
 assert(el('#telegram-link').href.startsWith("https://t.me/ExampleBot?start="),"private link");`)
			var command string
			if err := json.Unmarshal(b.Eval("document.querySelector('#telegram-command').value"), &command); err != nil {
				t.Fatal(err)
			}
			shot(t, b, "connect-"+lang, 390)
			b.Call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27})
			b.Call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27})
			b.Run(`await wait(()=>!el('#telegram-dialog').open);el('#telegram-open').click();
 assert(document.activeElement===el('#telegram-code'),'resume confirmation');`)
			stop := runBot(t, s.Telegram)
			bot.start(1, command)
			msg := bot.message(t)
			b.Run(`el('#telegram-code').value='` + msg[len(msg)-6:] + `';el('[data-telegram=confirm]').click();
 await wait(()=>document.querySelector('[data-telegram=test]'));
 assert(el('#telegram-open svg')&&!el('#telegram-dialog').open,'connected button after confirmation');`)
			stop()
			b.Navigate(testOrigin + "/monitors/" + id.String())
			b.Run(`await wait(()=>document.querySelector('[data-ready=yes]'));window.confirm=()=>true;
 el('#telegram-rule').click();await wait(()=>el('#telegram-rule').checked&&!el('main').hasAttribute('aria-busy'));
 assert(!el('main').dataset.dirty,'consent persisted separately');`)
			for _, theme := range []string{"light", "dark"} {
				b.Call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": theme}}})
				for _, width := range []int{320, 390, 768, 1440} {
					b.Viewport(width, 1000)
					for _, path := range []string{"/monitors", "/monitors/" + id.String(), "/notifications", "/admin/telegram", "/monitors/" + id.String() + "/runs"} {
						b.Navigate(testOrigin + path)
						b.Run(`await wait(()=>document.querySelector('[data-ready=yes]'));assert(document.documentElement.scrollWidth<=innerWidth,'overflow');assert(cspErrors.length===0,'CSP');const rect=s=>el(s).getBoundingClientRect();const account=el('.identity-copy > .account-link').getBoundingClientRect();
                      const tabs=[...document.querySelectorAll('.tabs a')];
                      assert(tabs.length===3&&tabs[2].pathname==='/admin/telegram','admin tab');
                      assert(tabs.every(a=>a.offsetTop===tabs[0].offsetTop&&a.offsetHeight===tabs[0].offsetHeight),'tab alignment');
                      const active=tabs.filter(a=>a.hasAttribute('aria-current'));
                      assert(active.length===1&&active[0].pathname===(location.pathname.startsWith('/monitors')?'/monitors':location.pathname),'active tab');
                      const badge=el('.identity-copy > .badge.green').getBoundingClientRect();
                      assert(badge.left>account.right&&badge.right<=innerWidth,'badge beside username');
                      assert(Math.abs(account.y+account.height/2-badge.y-badge.height/2)<1,'badge centerline');
                      const title=rect('h1'),action=document.querySelector('.page-heading [role=button]')?.getBoundingClientRect();
                      if(action&&action.top<title.bottom)assert(Math.abs(action.y+action.height/2-title.y-title.height/2)<1,'heading alignment');
                      const a=rect('.account-link'),i=rect('.identity svg');assert(Math.abs(a.y+a.height/2-i.y-i.height/2)<2,'shield alignment');if(document.querySelector('#editor')){assert(Math.abs(rect('[name=url]').left-rect('[name=accept]').left)<1,'field edge');assert(rect('[name=url]').height===rect('[name=accept]').height,'control height');assert(rect('#add-key').height===rect('#add-index').height,'button height')}`)
						if path == "/admin/telegram" {
							b.Run(`const token=el('#telegram-token').getBoundingClientRect(),save=el('[data-telegram=configure]').getBoundingClientRect(),remove=el('[data-telegram=remove]').getBoundingClientRect();
 assert(token.left===save.left&&save.height===remove.height&&(save.top===remove.top||save.left===remove.left),'admin controls');
 assert(!document.querySelector('#filters,[data-telegram=test]'),'no personal settings');`)
							shot(t, b, fmt.Sprintf("bot-%s-%s-%d", lang, theme, width), width)
						}
						if path == "/notifications" {
							b.Run(`const title=el('h1').getBoundingClientRect(),trigger=el('#telegram-open').getBoundingClientRect();
 assert(title.height<42,'single-line inbox title');
 assert(Math.abs(title.top+title.height/2-trigger.top-trigger.height/2)<1&&trigger.left>title.right,'telegram heading');
 assert(Math.abs(trigger.right-el('#filters').getBoundingClientRect().right)<1,'trigger right edge');
 assert(!el('#telegram-dialog').open&&el('#telegram-open svg'),'visible connection');
 const controls=[...document.querySelectorAll('#filters select,#filters input,#filters button')].map(e=>e.getBoundingClientRect());
 assert(controls.every(r=>r.height===controls[0].height)&&controls[2].top===controls[3].top,'filter alignment');`)
							shot(t, b, fmt.Sprintf("inbox-%s-%s-%d", lang, theme, width), width)
							b.Run(`el('#telegram-open').focus();el('#telegram-open').click();await frame();
 const dialog=el('#telegram-dialog');
 assert(dialog.open&&dialog.scrollWidth<=innerWidth,'connected dialog');
 const actions=[...document.querySelectorAll('#telegram > .row:last-child button')].map(e=>e.getBoundingClientRect());
 assert(actions.length===2&&actions[0].height===actions[1].height&&(actions[0].top===actions[1].top||actions[0].left===actions[1].left),'telegram alignment');`)
							shot(t, b, fmt.Sprintf("dialog-%s-%s-%d", lang, theme, width), width)
							b.Run(`el('#telegram-close').click();assert(!el('#telegram-dialog').open&&document.activeElement===el('#telegram-open'),'focus returned');`)
						}
						if path == "/monitors" {
							b.Run(`const offset=e=>{const r=document.createRange();r.selectNodeContents(e);const t=r.getBoundingClientRect(),b=e.getBoundingClientRect();return t.y+t.height/2-b.y-b.height/2;};
                              const run=el('.card [data-action=runs]'),history=el('.card a[role=button]');
                              assert(Math.abs(offset(run)-offset(history))<1,'button and link text centerlines');
                              const icon=el('.page-heading svg'),r=document.createRange();r.selectNode(icon.nextSibling);
                              const text=r.getBoundingClientRect(),svg=icon.getBoundingClientRect();
                              assert(Math.abs(text.y+text.height/2-svg.y-svg.height/2)<1,'create icon and text centerlines');`)
						}
						if path == "/monitors/"+id.String() {
							b.Run(`const save=el('#editor button[type=submit]'), cancel=el('#editor a[href="/monitors"]');
                              assert(!document.querySelector('#editor [data-action=delete]')&&el('aside [data-action=delete]'),'delete separated from save');
                              save.scrollIntoView({block:'center'});await frame();
                              const a=save.getBoundingClientRect(),b=cancel.getBoundingClientRect();
                              assert(a.height===b.height&&a.top===b.top,'save and cancel alignment '+JSON.stringify([a,b]));`)
							b.Run(`const f=el('[name=frequency]'),name=el('[name=name]'),url=el('[name=url]'),first=el('#editor article');
							  const a=f.getBoundingClientRect(),b=name.getBoundingClientRect();
							  assert(first.contains(f)&&a.top>b.bottom&&a.bottom<url.getBoundingClientRect().top,'frequency belongs below the name in the first box');
							  assert(Math.abs(a.left-b.left)<1&&Math.abs(a.right-b.right)<1&&a.height===b.height,'frequency and name fields align');
							  assert([...f.options].map(o=>o.value).join(',')==='0,60,180,360,720,1440','hourly is the shortest selectable interval');
							  assert(f.value==='60'&&el('#schedule-budget').textContent.includes('1'),'saved schedule budget');
							  assert(el('aside time').textContent,'next check');
							  f.scrollIntoView({block:'center'});await frame();`)
							shot(t, b, fmt.Sprintf("schedule-%s-%s-%d", lang, theme, width), width)
							b.Run(`assert(el('#telegram-rule').checked,'consent restored');const m=el("[name=message]"),r=el("[name=rule]").getBoundingClientRect(),a=m.getBoundingClientRect();assert(a.left===r.left&&a.width===r.width,"message alignment");m.scrollIntoView({block:"center"});await frame();`)
							shot(t, b, fmt.Sprintf("message-%s-%s-%d", lang, theme, width), width)
							b.Run(`el('#editor button[type=submit]').scrollIntoView({block:'center'});await frame();`)
							shot(t, b, fmt.Sprintf("actions-%s-%s-%d", lang, theme, width), width)
							b.Run(`window.scrollTo(0,0);await frame();`)
						}
						if path == "/monitors/"+id.String() || path == "/monitors" {
							shot(t, b, fmt.Sprintf("%s-%s-%d-%t", lang, theme, width, path == "/monitors"), width)
						}
					}
				}
			}
			b.Navigate(testOrigin + "/notifications")
			b.Run(`await wait(()=>document.querySelector('[data-ready=yes]'));
 window.confirm=()=>true;el('#telegram-open').click();el('[data-telegram=disconnect]').click();
 await wait(()=>document.querySelector('[data-telegram=connect]'));
 assert(!document.querySelector('#telegram-open svg')&&!el('#telegram-dialog').open,'disconnect clears status');`)
			b.Viewport(320, 1000)
			b.Run(`await frame();assert(el('h1').offsetHeight<42&&document.documentElement.scrollWidth<=innerWidth,'disconnected heading');`)
			shot(t, b, "disconnected-"+lang, 320)
			b.Viewport(1440, 1000)
			b.Run(`el('#filters [name=monitor]').selectedIndex=1;el('#filters [name=status]').value='unread';
 el('#filters [name=days]').value='2';el('#filters button').click();
 await wait(()=>location.search.includes('days=2')&&document.querySelector('[data-ready=yes]'));
 const page=el('#inbox-page');page.value='2';page.dispatchEvent(new Event('change'));
 await wait(()=>location.search.includes('page=2')&&document.querySelector('[data-ready=yes]'));
 assert(document.querySelectorAll('.card').length===2,'second filtered page');
 assert(el('#filters [name=monitor]').selectedIndex===1,'monitor retained');
 window.confirm=()=>false;el('#delete-matches').click();`)
			if _, e = db.Exec(`INSERT INTO notifications(owner,monitor,id,run,step,created) VALUES($1,$2,gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),now()-interval '5 days')`, o, id); e != nil {
				t.Fatal(e)
			}
			b.Run(`window.confirm=()=>true;el('#delete-matches').click();
 await wait(()=>document.querySelectorAll('.card').length===1&&!location.search.includes('page='));
 assert(location.search.includes('days=2'),'filter retained');`)
			var count int
			if err := db.QueryRow("SELECT count(*) FROM notifications WHERE owner=$1", o).Scan(&count); err != nil || count != 3 {
				t.Fatal(count, err)
			}
			b.Navigate(testOrigin + "/monitors")
			b.Run(`const header=el('header');el('a[href="/monitors/new"]').click();await wait(()=>document.querySelector('#editor'));
              assert(!document.querySelector('[data-action=delete]'),'no delete on creation');
              const name=el('[name=name]');name.value='Draft';name.dispatchEvent(new Event('input',{bubbles:true}));
              const original=window.confirm;let prompted=false;window.confirm=()=>{prompted=true;return false};
              el('#editor a[href="/monitors"]').click();await frame();assert(prompted&&name.isConnected,'keep draft');
              window.confirm=()=>true;el('#editor a[href="/monitors"]').click();await wait(()=>document.querySelector('.card h2 a'));
              window.confirm=original;assert(header===el('header')&&location.pathname==='/monitors','cancel returns to list');`)
			b.Run(`window.shell=el('header');el('.card h2 a').click();await wait(()=>document.querySelector('#editor'));assert(window.shell===el('header'),'stable header');el('#test').click();await wait(()=>document.querySelector('#result pre'));assert(!document.querySelector('#result img'),'inert output');assert(el('#result pre').textContent.includes('img'),'preview');el('#add-index').click();el('.path-part:last-child button').click();assert(el('.path-part input').type==='number','keyboard order');el('.path-part button:last-child').click();assert(document.querySelectorAll('.path-part').length===1,'remove');el('[name=name]').value='Updated';const f=el('[name=frequency]');f.value='180';f.dispatchEvent(new Event('input',{bubbles:true}));assert(parseFloat(el('#schedule-budget').textContent.split('·')[1].trim().replace(',','.'))===0.33,'proposed usage');el('button[type=submit]').click();`)
			b.Run(`await wait(()=>document.querySelector('h1')?.textContent==='Updated');assert(window.shell===el('header'),'shell after save');assert(el('[name=frequency]').value==='180','frequency persisted');`)
			b.Run(`await wait(()=>!document.querySelector('.htmx-settling'));el('a[href="/notifications"]').click();
             await wait(()=>location.pathname==='/notifications'&&!document.querySelector('#editor,.htmx-settling'));
             history.back();await wait(()=>document.querySelector('#editor')&&document.querySelector('h1')?.textContent==='Updated');
             await wait(()=>!document.querySelector('.htmx-settling'));assert(el('[name=name]').value==='Updated','fresh history');
             const old=window.confirm;window.confirm=()=>false;
             el('[name=name]').value='Keep draft';el('[name=name]').dispatchEvent(new Event('input',{bubbles:true}));
             el('a[href="/notifications"]').click();await frame();
             assert(el('[name=name]').value==='Keep draft','guard draft');window.confirm=old;`)
			b.AssertNoErrors()
		})
	}
}
func shot(t *testing.T, b *browser.Browser, name string, width int) {
	dir := os.Getenv("WATCHTOWER_SCREENSHOTS")
	if dir == "" {
		return
	}
	var v struct{ Data string }
	if e := json.Unmarshal(b.Call("Page.captureScreenshot", map[string]any{"format": "png", "clip": map[string]any{"x": 0, "y": json.RawMessage(b.Eval("window.scrollY")), "width": width, "height": 1000, "scale": 0.5}}), &v); e != nil {
		t.Fatal(e)
	}
	data, e := base64.StdEncoding.DecodeString(v.Data)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, name+".png"), data, 0600); e != nil {
		t.Fatal(e)
	}
}
