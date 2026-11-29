// The door's only script: it refreshes the desktops list, keeps the
// player's link alive, and says why a stream ended. Every page works
// without it but the player.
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
      fetch('/desktops/list', { credentials: 'same-origin' }).then(function (r) {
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

  function ended(why, signIn) {
    clearInterval(timer);
    screen.removeAttribute('src');
    screen.hidden = true;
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
      if (!screen.getAttribute('src')) {
        screen.src = st.src;
      }
    } else {
      noteText.textContent = 'Pairing this browser with ' + st.desktop + '. No PIN to type.';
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
  keep();
})();
