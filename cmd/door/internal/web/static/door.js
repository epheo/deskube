// The door's only script: it refreshes the desktops list, keeps the
// player's link alive, says why a stream ended, sizes the desktop to the
// player's frame, and moves text between the person's clipboard and
// their desktop's. Every page works without it but the player.
(function () {
  'use strict';
  var meta = document.querySelector('meta[name="door-csrf"]');
  var csrf = meta ? meta.content : '';
  var body = document.body;
  var page = body.dataset.page;

  document.querySelectorAll('a[data-popup]').forEach(function (a) {
    a.addEventListener('click', function (e) {
      e.preventDefault();
      window.open(a.href, 'door-signin', 'popup,width=480,height=680');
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

  if (page === 'desktops') {
    var box = document.getElementById('desks');
    setInterval(function () {
      if (document.hidden) {
        return;
      }
      fetch(body.dataset.list || '/desktops/list', { credentials: 'same-origin' }).then(function (r) {
        if (r.status === 401) {
          location.href = r.headers.get('X-Door-Sign-In') || '/signin';
          return;
        }
        if (r.ok) {
          return r.text().then(function (html) {
            // The door rendered and escaped it.
            box.innerHTML = html;
          });
        }
      }).catch(function () {});
    }, 5000);
    return;
  }

  if (page !== 'player') {
    return;
  }
  var id = body.dataset.grant;
  var screen = document.getElementById('screen');
  var state = document.getElementById('state');
  var note = document.getElementById('note');
  var noteText = document.getElementById('note-text');
  var acts = document.getElementById('note-acts');
  var again = document.getElementById('again');
  var ends = document.getElementById('ends');
  var timer = null;
  var labels = { pairing: 'Pairing', ready: 'Ready', ended: 'Ended' };
  var paste = document.getElementById('paste');
  var copy = document.getElementById('copy');
  var said = document.getElementById('clip-said');
  var sizeSaid = document.getElementById('size-said');

  function ended(why, signIn) {
    clearInterval(timer);
    clearTimeout(settle);
    entry = '';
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
    acts.hidden = false;
    state.textContent = labels.ended;
    if (signIn) {
      var home = document.getElementById('note-home');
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
      entry = st.src;
      if (!shown) {
        follow();
      }
    } else {
      noteText.textContent = 'Connecting to ' + st.desktop + '.';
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

  function call(verb) {
    return fetch('/api/play/' + encodeURIComponent(id) + '/' + verb, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'X-Door-CSRF': csrf }
    }).then(function (r) {
      return r.json().then(function (j) {
        if (r.status === 401) {
          ended(j.why, j.signIn);
          return null;
        }
        if (!r.ok) {
          ended(j.why);
          return null;
        }
        return j;
      });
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
    }).catch(function () {
      noteText.textContent = 'The door does not answer. Trying again.';
    });
  }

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
    return fetch('/api/play/' + encodeURIComponent(id) + '/resize', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'X-Door-CSRF': csrf }
    }).then(function (r) {
      return r.json().then(function (j) {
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
      });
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

  document.getElementById('fullscreen').addEventListener('click', function () {
    if (screen.requestFullscreen) {
      screen.requestFullscreen();
    }
  });
  document.getElementById('leave').addEventListener('click', function () {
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

  function tell(text) {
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
      tell('');
      if (!navigator.clipboard || !navigator.clipboard.readText) {
        tell(words.read);
        return;
      }
      navigator.clipboard.readText().then(function (text) {
        if (!text) {
          tell(words.none);
          return;
        }
        return clip('set', text).then(function (r) {
          if (r.ok) {
            tell('Sent to the desktop. Press Ctrl+V there to paste.');
            return;
          }
          return refusal(r).then(tell);
        }, function () {
          tell(words.door);
        });
      }, function () {
        tell(words.read);
      });
    });
  }

  if (copy) {
    copy.addEventListener('click', function () {
      tell('');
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
        tell('Copied from the desktop.');
      }, function () {
        text.then(function () {
          tell(words.write);
        }, function (why) {
          tell(typeof why === 'string' ? why : words.door);
        });
      });
    });
  }
  keep();
})();
