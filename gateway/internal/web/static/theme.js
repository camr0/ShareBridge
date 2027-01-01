(function () {
  var KEY = 'sharebridge.theme';
  var choices = ['system', 'light', 'dark'];
  var mq = window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)') : null;

  function readChoice() {
    try {
      var value = localStorage.getItem(KEY);
      if (choices.indexOf(value) !== -1) return value;
    } catch (e) {}
    return 'system';
  }

  function resolve(choice) {
    if (choice === 'light' || choice === 'dark') return choice;
    return mq && mq.matches ? 'dark' : 'light';
  }

  function updateMeta(resolved) {
    var meta = document.querySelector('meta[name="theme-color"]');
    if (!meta) {
      meta = document.createElement('meta');
      meta.name = 'theme-color';
      document.head.appendChild(meta);
    }
    meta.content = resolved === 'dark' ? '#10131f' : '#f6f7fb';
  }

  var choice = readChoice();

  function syncButtons() {
    var buttons = document.querySelectorAll('[data-theme-choice]');
    for (var i = 0; i < buttons.length; i++) {
      var active = buttons[i].getAttribute('data-theme-choice') === choice;
      buttons[i].setAttribute('aria-pressed', active ? 'true' : 'false');
    }
  }

  function apply(next, persist) {
    choice = next;
    if (persist) {
      try { localStorage.setItem(KEY, next); } catch (e) {}
    }
    var resolved = resolve(next);
    document.documentElement.setAttribute('data-theme', resolved);
    document.documentElement.setAttribute('data-theme-choice', next);
    updateMeta(resolved);
    syncButtons();
  }

  apply(choice, false);

  if (mq) {
    var onChange = function () {
      if (choice === 'system') apply('system', false);
    };
    if (mq.addEventListener) mq.addEventListener('change', onChange);
    else if (mq.addListener) mq.addListener(onChange);
  }

  window.addEventListener('storage', function (event) {
    if (event.key === KEY) apply(readChoice(), false);
  });

  window.addEventListener('click', function (event) {
    var target = event.target;
    var button = target && target.closest ? target.closest('[data-theme-choice]') : null;
    if (!button) return;
    var next = button.getAttribute('data-theme-choice');
    if (choices.indexOf(next) !== -1) apply(next, true);
  });

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', syncButtons);
  } else {
    syncButtons();
  }

  window.ShareBridgeTheme = {
    get: function () { return choice; },
    set: function (next) {
      if (choices.indexOf(next) !== -1) apply(next, true);
    }
  };
})();
