// The door's only script: it refreshes the desktops list and a start's
// steps, opens a desktop once it is ready, keeps the player's link
// alive, says why a stream ended, sizes the desktop to the player's
// frame, moves text between the person's clipboard and their desktop's,
// and puts times in the browser's own zone. Every page works without it
// but the player.
(function () {
  'use strict';
  var meta = document.querySelector('meta[name="door-csrf"]');
  var csrf = meta ? meta.content : '';
  var body = document.body;
  var page = body.dataset.page;

  function $(id) {
    return document.getElementById(id);
  }

  function pad(n) {
    return (n < 10 ? '0' : '') + n;
  }

  function hhmm(d) {
    return pad(d.getHours()) + ':' + pad(d.getMinutes());
  }

  // The page says each time in UTC; the browser knows its own zone.
  function localize(root) {
    var today = new Date().toDateString();
    root.querySelectorAll('time[data-clock]').forEach(function (t) {
      var d = new Date(t.getAttribute('datetime'));
      if (isNaN(d.getTime())) {
        return;
      }
      var text = hhmm(d);
      if (d.toDateString() !== today) {
        text = d.toLocaleDateString([], { day: 'numeric', month: 'short' }) + ', ' + text;
      }
      t.textContent = text;
    });
  }
  localize(document);

  document.querySelectorAll('a[data-popup]').forEach(function (a) {
    a.addEventListener('click', function (e) {
      e.preventDefault();
      window.open(a.href, 'door-signin', 'popup,width=480,height=680');
    });
  });

  // A desktop's own window: one per desktop, its name the desktop's, so
  // a second Open reuses it. Same origin, so the same session and the
  // same checks: the form posts there as it would here.
  var ownFeatures = 'popup,width=1280,height=800';
  document.addEventListener('submit', function (e) {
    var form = e.target;
    if (!form.dataset || !form.dataset.own) {
      return;
    }
    e.preventDefault();
    var name = form.dataset.own;
    if (window.open('', name, ownFeatures)) {
      form.target = name;
    }
    form.submit();
    form.target = '_blank';
    var menu = form.closest('details');
    if (menu) {
      menu.open = false;
    }
  }, true);

  // One menu open at a time; a click elsewhere or Esc closes it.
  document.addEventListener('click', function (e) {
    document.querySelectorAll('details.menu[open]').forEach(function (d) {
      if (!d.contains(e.target)) {
        d.open = false;
      }
    });
  });
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') {
      return;
    }
    document.querySelectorAll('details.menu[open]').forEach(function (d) {
      d.open = false;
      d.querySelector('summary').focus();
    });
  });

  if (page === 'continue') {
    if (body.dataset.popup === 'true' && window.opener) {
      window.close();
      return;
    }
    // Same origin, so the SameSite=Strict session cookie goes with it.
    location.replace(body.dataset.to || '/');
    return;
  }

  // fragment reads a part of the page again: the door rendered and
  // escaped it.
  function fragment(path, into, done) {
    fetch(path, { credentials: 'same-origin' }).then(function (r) {
      if (r.status === 401) {
        location.href = r.headers.get('X-Door-Sign-In') || '/signin';
        return;
      }
      if (r.status === 404) {
        location.reload();
        return;
      }
      if (r.ok) {
        return r.text().then(function (html) {
          into.innerHTML = html;
          localize(into);
          if (done) {
            done();
          }
        });
      }
    }).catch(function () {});
  }

  // Nothing is read again under a person's hand: an open menu or a
  // field in use would be swept away.
  function busyIn(el) {
    var at = document.activeElement;
    return !!el.querySelector('details[open]') ||
      !!at && el.contains(at) && /^(INPUT|TEXTAREA|SELECT)$/.test(at.tagName);
  }

  if (page === 'desktops') {
    var box = $('desks');
    var findBox = $('find-box');
    var find = $('find');
    var none = $('found-none');
    var filter = function () {
      if (!find) {
        return;
      }
      var q = find.value.trim().toLowerCase();
      var shown = 0;
      box.querySelectorAll('[data-find]').forEach(function (tile) {
        var hit = !q || tile.dataset.find.indexOf(q) >= 0;
        tile.hidden = !hit;
        if (hit) {
          shown++;
        }
      });
      none.hidden = !q || shown > 0;
    };
    if (findBox) {
      findBox.hidden = false;
      find.addEventListener('input', filter);
    }
    setInterval(function () {
      if (document.hidden || busyIn(box)) {
        return;
      }
      fragment(body.dataset.list || '/desktops/list', box, filter);
    }, 5000);

    // Shown only where the browser offers to install the door.
    var install = $('install');
    var offer = null;
    window.addEventListener('beforeinstallprompt', function (e) {
      e.preventDefault();
      offer = e;
      install.hidden = false;
    });
    window.addEventListener('appinstalled', function () {
      install.hidden = true;
    });
    $('install-go').addEventListener('click', function () {
      if (!offer) {
        return;
      }
      offer.prompt();
      offer.userChoice.then(function () {
        offer = null;
        install.hidden = true;
      });
    });
    return;
  }

  if (page === 'starting') {
    var start = $('start');
    var opened = false;
    var openWhenReady = function () {
      var go = start.querySelector('form[data-auto]');
      if (go && !opened) {
        opened = true;
        go.submit();
      }
    };
    start.addEventListener('click', function (e) {
      if (e.target.id !== 'copy-admin') {
        return;
      }
      var text = $('for-admin');
      var said = $('copied');
      var fallback = function () {
        text.focus();
        text.select();
        said.textContent = 'Selected: press Ctrl+C to copy it.';
      };
      if (!navigator.clipboard || !navigator.clipboard.writeText) {
        fallback();
        return;
      }
      navigator.clipboard.writeText(text.value).then(function () {
        said.textContent = 'Copied.';
      }, fallback);
    });
    var copyButton = function () {
      var b = $('copy-admin');
      if (b) {
        b.hidden = false;
      }
    };
    copyButton();
    openWhenReady();
    setInterval(function () {
      if (document.hidden || opened || busyIn(start) || $('for-admin')) {
        return;
      }
      fragment(body.dataset.steps, start, function () {
        copyButton();
        openWhenReady();
      });
    }, 2000);
    return;
  }

  if (page !== 'player') {
    return;
  }
  var id = body.dataset.grant;
  var stage = $('stage');
  var screen = $('screen');
  var state = $('state');
  var note = $('note');
  var noteText = $('note-text');
  var noteTook = $('note-took');
  var acts = $('note-acts');
  var again = $('again');
  var ends = $('ends');
  var timer = null;
  var labels = { pairing: 'Pairing', ready: 'Ready', ended: 'Ended' };
  var paste = $('paste');
  var copy = $('copy');
  var said = $('clip-said');
  var sizeSaid = $('size-said');
  var controls = $('controls');
  var handle = $('handle');
  var fullscreen = $('fullscreen');
  var hint = $('hint');
  var own = $('own');
  var awayBox = $('away');
  var awayText = $('away-text');

  // The controls float over the stream and step aside when left alone;
  // the handle at the top edge brings them back. The frame's own events
  // never reach this page: only the door's elements can call them.
  var calmTimer = null;
  function calm() {
    if (!entry || controls.matches(':hover') || controls.contains(document.activeElement) ||
        controls.querySelector('details[open]')) {
      calmTimer = setTimeout(calm, 1500);
      return;
    }
    body.classList.add('calm');
  }
  function wake() {
    body.classList.remove('calm');
    clearTimeout(calmTimer);
    calmTimer = setTimeout(calm, 3000);
  }
  ['mouseenter', 'click', 'focus'].forEach(function (ev) {
    handle.addEventListener(ev, wake);
  });
  controls.addEventListener('mousemove', wake);
  controls.addEventListener('focusin', wake);

  function ended(why, signIn) {
    clearInterval(timer);
    clearTimeout(settle);
    clearTimeout(retry);
    entry = '';
    every = 0;
    lost = null;
    awayBox.hidden = true;
    stage.classList.remove('dim');
    sizeSaid.textContent = '';
    screen.removeAttribute('src');
    screen.hidden = true;
    [paste, copy, said].forEach(function (el) {
      if (el) {
        el.hidden = true;
      }
    });
    note.hidden = false;
    noteText.textContent = why;
    noteTook.textContent = '';
    acts.hidden = false;
    state.textContent = labels.ended;
    wake();
    clearTimeout(calmTimer);
    if (signIn) {
      var home = $('note-home');
      home.textContent = 'Sign in again';
      home.href = signIn;
    }
  }

  function show(st) {
    state.textContent = labels[st.state] || st.state;
    if (st.state === 'ended') {
      ended(st.reason);
      return;
    }
    if (st.state === 'ready') {
      note.hidden = true;
      screen.hidden = false;
      if (!entry) {
        wake();
      }
      entry = st.src;
      if (!shown) {
        follow();
      }
    } else {
      noteText.textContent = 'Connecting this browser to ' + st.desktop + '.';
      noteTook.textContent = st.age + ' s';
    }
    var left = st.signInLeft;
    if (left < 15 * 60) {
      ends.textContent = left > 90 ? 'in ' + Math.round(left / 60) + ' minutes' : 'in a minute';
      again.hidden = false;
    } else {
      again.hidden = true;
    }
    schedule(st.state === 'pairing' ? 2000 : 20000);
  }

  // A call the door answered, in JSON: anything else is the link down,
  // between the browser and the door, and not the door's word.
  function post(verb) {
    return fetch('/api/play/' + encodeURIComponent(id) + '/' + verb, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'X-Door-CSRF': csrf }
    }).then(function (r) {
      return r.json().then(function (j) {
        return { r: r, j: j };
      }, function () {
        throw new Error('no answer from the door');
      });
    });
  }

  function call(verb) {
    return post(verb).then(function (x) {
      back();
      if (x.r.status === 401) {
        ended(x.j.why, x.j.signIn);
        return null;
      }
      if (!x.r.ok) {
        ended(x.j.why);
        return null;
      }
      return x.j;
    });
  }

  var every = 0;
  function schedule(ms) {
    if (ms === every) {
      return;
    }
    every = ms;
    clearInterval(timer);
    timer = setInterval(keep, ms);
  }

  function keep() {
    call('keep').then(function (st) {
      if (st) {
        show(st);
      }
    }, away);
  }

  // The link drops: the door's own calls fail. The frame is the
  // bridge's, sandboxed, and says nothing to this page: these calls are
  // all the page can tell by.
  var tries = 5;
  var tried = 0;
  var lost = null;
  var retry = null;
  function away() {
    if (!entry && !lost && screen.hidden) {
      noteText.textContent = 'The door does not answer. Trying again.';
      return;
    }
    if (!lost) {
      lost = new Date();
      tried = 0;
      clearInterval(timer);
      every = 0;
      stage.classList.add('dim');
      awayBox.hidden = false;
    }
    tried++;
    var at = 'The link dropped at ' + hhmm(lost) + '. ';
    if (tried >= tries) {
      awayText.textContent = at + 'The door did not answer after ' + tries + ' tries.';
      return;
    }
    var wait = Math.min(30, Math.pow(2, tried));
    awayText.textContent = at + 'Try ' + (tried + 1) + ' of ' + tries + ', in ' + wait + ' s.';
    clearTimeout(retry);
    retry = setTimeout(keep, wait * 1000);
  }

  // The door answers again: the stream it carried did not survive, so
  // the frame loads anew.
  function back() {
    if (!lost) {
      return;
    }
    lost = null;
    clearTimeout(retry);
    stage.classList.remove('dim');
    awayBox.hidden = true;
    var src = screen.getAttribute('src');
    if (src) {
      screen.setAttribute('src', src);
    }
  }

  $('away-now').addEventListener('click', function () {
    clearTimeout(retry);
    awayText.textContent = 'The link dropped at ' + hhmm(lost || new Date()) + '. Trying now.';
    keep();
  });

  // The desktop takes the frame's size in device pixels: at the stream's
  // start, then a second after the frame last changed size, a window
  // resized or zoomed, full screen in or out. The frame gets the size
  // alone, in its address, as the bridge's page reads it.
  var most = [3840, 2160];
  // Encoders refuse frames too small.
  var least = [320, 200];
  var settle = null;
  var entry = '';
  var shown = '';
  var busy = false;
  var pending = false;

  function even(n, lo, hi) {
    return Math.min(hi, Math.max(lo, Math.round(n / 2) * 2));
  }

  function wanted() {
    var r = screen.getBoundingClientRect();
    var k = window.devicePixelRatio || 1;
    var w = r.width * k;
    var h = r.height * k;
    if (w < 1 || h < 1) {
      return null;
    }
    var fit = Math.min(1, most[0] / w, most[1] / h);
    return [even(w * fit, least[0], most[0]), even(h * fit, least[1], most[1])];
  }

  function later() {
    clearTimeout(settle);
    settle = setTimeout(follow, 1000);
  }

  // Sunshine sets the desktop's size when it launches the app, never when
  // a stream resumes it: the door closes the app first. A refusal that
  // ends the link ends the player; any other still plays, at the former
  // size.
  function resize() {
    return post('resize').then(function (x) {
      var r = x.r;
      var j = x.j;
      if (r.status === 401) {
        ended(j.why, j.signIn);
        return false;
      }
      if (r.status === 404 || j.state === 'ended') {
        ended(j.why || j.reason);
        return false;
      }
      if (!r.ok) {
        sizeSaid.textContent = j.why;
      }
      return true;
    }).catch(function () {
      return true;
    });
  }

  function follow() {
    clearTimeout(settle);
    if (!entry || screen.hidden) {
      return;
    }
    if (busy) {
      pending = true;
      return;
    }
    var size = wanted();
    if (!size || size.join('x') === shown) {
      return;
    }
    busy = true;
    var saying = 'Resizing to ' + size.join('x') + '.';
    sizeSaid.textContent = saying;
    resize().then(function (go) {
      busy = false;
      if (!go || !entry) {
        return;
      }
      var u = new URL(entry, location.href);
      u.searchParams.set('videoSize', 'custom');
      u.searchParams.set('videoSizeCustom.width', String(size[0]));
      u.searchParams.set('videoSizeCustom.height', String(size[1]));
      shown = size.join('x');
      screen.src = u.pathname + u.search;
      screen.addEventListener('load', function () {
        if (sizeSaid.textContent === saying) {
          sizeSaid.textContent = '';
        }
      }, { once: true });
      if (pending) {
        pending = false;
        later();
      }
    });
  }

  if (window.ResizeObserver) {
    new ResizeObserver(later).observe(screen);
  }

  // Full screen holds the stage, controls and all: the frame may not go
  // full screen on its own. Where the browser has Keyboard Lock, every
  // key goes to the desktop and Esc is held to leave.
  var hintTimer = null;
  function tell(locked) {
    hint.querySelectorAll('[data-lock]').forEach(function (el) {
      el.hidden = !locked;
    });
    hint.querySelectorAll('[data-nolock]').forEach(function (el) {
      el.hidden = locked;
    });
    hint.hidden = false;
    clearTimeout(hintTimer);
    hintTimer = setTimeout(function () {
      hint.hidden = true;
    }, 6000);
  }
  fullscreen.addEventListener('click', function () {
    if (document.fullscreenElement) {
      document.exitFullscreen();
      return;
    }
    if (!stage.requestFullscreen) {
      return;
    }
    stage.requestFullscreen().then(function () {
      if (navigator.keyboard && navigator.keyboard.lock) {
        return navigator.keyboard.lock().then(function () {
          tell(true);
        }, function () {
          tell(false);
        });
      }
      tell(false);
    }).catch(function () {});
  });
  document.addEventListener('fullscreenchange', function () {
    var on = document.fullscreenElement === stage;
    fullscreen.textContent = on ? 'Leave full screen' : 'Full screen';
    if (!on) {
      hint.hidden = true;
      if (navigator.keyboard && navigator.keyboard.unlock) {
        navigator.keyboard.unlock();
      }
    }
  });

  // Its own window plays it there, as a new link, and this page lets
  // its own go.
  if (window.name !== body.dataset.window) {
    own.hidden = false;
  }
  own.addEventListener('click', function () {
    var name = body.dataset.window;
    var w = window.open('', name, ownFeatures);
    if (!w) {
      say('The browser kept the window from opening: allow pop-ups for this site.');
      return;
    }
    var reopen = $('reopen');
    reopen.target = name;
    reopen.submit();
    reopen.target = '';
    call('leave').finally(function () {
      location.href = '/';
    });
  });

  $('leave').addEventListener('click', function () {
    call('leave').finally(function () {
      location.href = '/';
    });
  });

  // The text goes between the person's clipboard and the door's API
  // alone: never to the frame, by message or address.
  var clipPath = '/api/clipboard/' + encodeURIComponent(body.dataset.ns) + '/' +
    encodeURIComponent(body.dataset.desktop) + '/';
  var words = {
    door: 'The door does not answer. Try again.',
    read: 'The browser did not let the door read your clipboard.',
    write: 'The browser did not let the door write your clipboard.',
    none: 'Your clipboard holds no text.',
    empty: 'The desktop\'s clipboard is empty.'
  };

  function say(text) {
    said.textContent = text;
  }

  function clip(verb, text) {
    var headers = { 'X-Door-CSRF': csrf };
    var init = { method: 'POST', credentials: 'same-origin', headers: headers };
    if (verb === 'set') {
      headers['Content-Type'] = 'text/plain; charset=utf-8';
      init.body = text;
    }
    return fetch(clipPath + verb, init);
  }

  function refusal(r) {
    return r.json().then(function (j) {
      return j.why || words.door;
    }, function () {
      return words.door;
    });
  }

  if (paste) {
    paste.addEventListener('click', function () {
      say('');
      if (!navigator.clipboard || !navigator.clipboard.readText) {
        say(words.read);
        return;
      }
      navigator.clipboard.readText().then(function (text) {
        if (!text) {
          say(words.none);
          return;
        }
        return clip('set', text).then(function (r) {
          if (r.ok) {
            say('Sent to the desktop. Press Ctrl+V there to paste.');
            return;
          }
          return refusal(r).then(say);
        }, function () {
          say(words.door);
        });
      }, function () {
        say(words.read);
      });
    });
  }

  if (copy) {
    copy.addEventListener('click', function () {
      say('');
      var text = clip('read').then(function (r) {
        if (r.status === 204) {
          throw words.empty;
        }
        if (!r.ok) {
          return refusal(r).then(function (why) {
            throw why;
          });
        }
        return r.text();
      }, function () {
        throw words.door;
      });
      // Written within the click, the text to come: a browser lets a page
      // write the clipboard only while the click is fresh.
      var wrote;
      if (window.ClipboardItem && navigator.clipboard && navigator.clipboard.write) {
        wrote = navigator.clipboard.write([new ClipboardItem({
          'text/plain': text.then(function (t) {
            return new Blob([t], { type: 'text/plain' });
          })
        })]);
      } else if (navigator.clipboard && navigator.clipboard.writeText) {
        wrote = text.then(function (t) {
          return navigator.clipboard.writeText(t);
        });
      } else {
        wrote = Promise.reject(new Error('no clipboard'));
      }
      wrote.then(function () {
        say('Copied from the desktop.');
      }, function () {
        text.then(function () {
          say(words.write);
        }, function (why) {
          say(typeof why === 'string' ? why : words.door);
        });
      });
    });
  }
  keep();
})();
