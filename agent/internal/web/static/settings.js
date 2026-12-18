// Each form[data-setting] saves one setting: text fields on submit, other controls on change.
(() => {
  const TYPED = 'input:not([role])';

  document.addEventListener('submit', event => {
    if (event.target.method !== 'dialog') event.preventDefault();
  });

  const say = (box, text, state = '') => {
    const status = box.querySelector('[role=status]');
    clearTimeout(status.timer);
    status.textContent = text;
    status.dataset.state = state;
    const field = box.querySelector(TYPED);
    if (state === 'error') field?.setAttribute('aria-invalid', 'true');
    else field?.removeAttribute('aria-invalid');
    if (text === 'Saved' || text === 'Copied') status.timer = setTimeout(say, 2500, box, '');
  };

  const put = async (box, name, value) => {
    const slow = setTimeout(say, 400, box, 'Saving…');
    try {
      const response = await fetch('/api/settings', {
        method: 'PUT',
        headers: { 'X-Requested-With': 'XMLHttpRequest' },
        body: new URLSearchParams({ [name]: value }),
        signal: AbortSignal.timeout(15000),
      }).catch(() => { throw new Error('Not saved. The agent did not respond.'); });
      if (response.ok) return;
      // A proxy in front of the agent may answer with an HTML error page.
      const plain = response.headers.get('Content-Type')?.startsWith('text/plain');
      throw new Error(plain ? await response.text() : `Not saved (error ${response.status}).`);
    } finally {
      clearTimeout(slow);
    }
  };

  const dialog = document.getElementById('confirm-dialog');
  const confirmed = control => new Promise(resolve => {
    dialog.querySelector('h3').textContent = control.dataset.confirm;
    dialog.querySelector('p').textContent = control.dataset.confirmText;
    dialog.querySelector('[value=confirm]').textContent = control.dataset.confirmAction;
    dialog.returnValue = '';
    dialog.addEventListener('close', () => resolve(dialog.returnValue === 'confirm'), { once: true });
    dialog.showModal();
  });

  const onEscape = (form, cancel) => form.addEventListener('keydown', event => {
    if (event.key === 'Escape') cancel();
  });

  let refreshID = 0;
  const refreshIntegrations = async () => {
    const id = ++refreshID;
    try {
      const response = await fetch('/api/settings/integrations', { cache: 'no-store' });
      const rows = await response.json();
      if (id !== refreshID) return;
      for (const row of rows) {
        document.getElementById(row.ID + '-state').textContent = row.Status;
        document.querySelector('#' + row.ID + ' [role=switch]').sync(row);
      }
    } catch {
      // A later refresh will pick up a missed poll.
    }
  };
  setInterval(() => { if (!document.hidden) refreshIntegrations(); }, 5000);

  const test = document.getElementById('test-immich');
  const testBox = test.parentElement;
  test.addEventListener('click', async () => {
    if (document.querySelector('#immich .setting-actions:not([hidden])')) {
      say(testBox, 'Save your changes before testing.', 'error');
      return;
    }
    const fields = document.querySelectorAll('#immich .setting input:not([disabled])');
    fields.forEach(field => { field.disabled = true; });
    test.disabled = true;
    say(testBox, 'Testing…');
    try {
      const response = await fetch('/api/settings/immich/test', {
        method: 'POST',
        headers: { 'X-Requested-With': 'XMLHttpRequest' },
        signal: AbortSignal.timeout(10000),
      });
      if (response.ok) say(testBox, 'Connection successful');
      else say(testBox, await response.text(), 'error');
    } catch {
      say(testBox, 'The agent did not respond.', 'error');
    }
    fields.forEach(field => { field.disabled = false; });
    test.disabled = false;
  });
  document.getElementById('immich').addEventListener('input', () => say(testBox, ''));

  const bind = form => {
    const control = form.querySelector('[name]');
    const actions = form.querySelector('.setting-actions');
    const isSwitch = control.type === 'checkbox';
    const read = () => isSwitch ? String(control.checked) : control.value.trim();
    const write = value => { if (isSwitch) control.checked = value === 'true'; else control.value = value; };
    let saved = read(), wanted = saved, busy = false;

    if (isSwitch && form.closest('.integration')) {
      control.sync = row => {
        if (busy || dialog.open) return;
        control.disabled = !row.Configured;
        saved = wanted = String(row.Enabled);
        write(saved);
      };
    }

    const showActions = () => {
      if (!actions) return;
      const hide = read() === saved;
      if (hide && actions.contains(document.activeElement)) control.focus();
      actions.hidden = hide;
    };

    // One request at a time, so `saved` always matches the agent and the last choice wins.
    const commit = async () => {
      wanted = read();
      if (busy || wanted === saved) return;
      busy = true;
      let failure = '';
      while (wanted !== saved) {
        const value = wanted;
        try {
          await put(form, control.name, value);
          saved = value;
        } catch (error) {
          if (wanted !== value) continue;
          wanted = saved;
          failure = error.message;
        }
      }
      busy = false;
      if (form.closest('.integration')) refreshIntegrations();
      if (failure && !control.matches(TYPED)) write(saved);
      say(form, failure || form.dataset.saved || 'Saved', failure && 'error');
      showActions();
    };

    const cancel = () => {
      write(saved);
      say(form, '');
      commit();
      showActions();
    };

    control.addEventListener('input', () => { say(form, ''); showActions(); });
    if (!actions) control.addEventListener('change', async () => {
      if (isSwitch && !control.checked && control.dataset.confirm) {
        control.checked = true;
        if (!await confirmed(control)) return;
        control.checked = false;
      }
      if (control.dataset.confirmLower !== undefined && Number(control.value) < Number(saved)) {
        const lower = control.value;
        write(saved);
        if (!await confirmed(control)) return;
        write(lower);
      }
      commit();
    });
    form.addEventListener('submit', commit);
    form.addEventListener('reset', event => { event.preventDefault(); cancel(); });
    onEscape(form, cancel);
  };
  document.querySelectorAll('form[data-setting]').forEach(form => {
    if (!form.querySelector(TYPED + '[disabled]')) bind(form);
  });

  const reveal = (button, show) => {
    document.getElementById(button.dataset.reveal).type = show ? 'text' : 'password';
    button.textContent = show ? 'Hide' : 'Show';
  };
  document.querySelectorAll('[data-reveal]').forEach(button => {
    button.addEventListener('click', () => reveal(button, button.textContent === 'Show'));
  });

  const row = document.getElementById('access-switch');
  const toggle = document.getElementById('access-enabled');
  const change = document.getElementById('access-change');
  const form = document.getElementById('access-form');
  const password = document.getElementById('share-password');
  let isSet = toggle.checked, busy = false;

  const show = open => {
    const hadFocus = form.contains(document.activeElement);
    form.hidden = !open;
    if (!open) {
      password.value = '';
      reveal(form.querySelector('[data-reveal]'), false);
      say(form, '');
    }
    change.hidden = !isSet || open;
    document.getElementById('access-pending').textContent = isSet
      ? 'Your current password stays in use until you set the new one.'
      : 'Not on yet. Links will not ask for this password until you set it.';
    toggle.checked = isSet;
    toggle.indeterminate = open && !isSet;
    if (open) password.focus();
    else if (hadFocus) (isSet ? change : toggle).focus();
  };
  const save = async (box, name, value) => {
    if (busy) return;
    busy = true;
    try {
      await put(box, name, value);
      isSet = name === 'share_password';
      show(false);
      say(row, 'Saved');
    } catch (error) {
      say(box, error.message, 'error');
    }
    busy = false;
  };

  toggle.addEventListener('change', async () => {
    const opening = !isSet && form.hidden;
    toggle.checked = isSet;
    toggle.indeterminate = !isSet && !form.hidden;
    if (busy) return;
    say(row, '');
    if (!isSet) show(opening);
    else if (await confirmed(toggle)) save(row, 'clear_share_password', 'true');
  });
  change.addEventListener('click', () => { say(row, ''); show(true); });
  const cancel = () => { if (!busy) show(false); };
  password.addEventListener('input', () => { if (!busy) say(form, ''); });
  form.addEventListener('submit', () => save(form, 'share_password', password.value));
  form.addEventListener('reset', event => { event.preventDefault(); cancel(); });
  onEscape(form, cancel);

  document.querySelectorAll('[data-copy]').forEach(button => {
    button.addEventListener('click', async () => {
      const source = document.getElementById(button.dataset.copy);
      try {
        await navigator.clipboard.writeText(source.textContent);
        say(button.parentElement, 'Copied');
      } catch {
        getSelection().selectAllChildren(source);
        say(button.parentElement, 'Selected. Copy it with your keyboard.');
      }
    });
  });
})();
