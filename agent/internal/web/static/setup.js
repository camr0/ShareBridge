(() => {
  const form = document.querySelector('form');
  const cards = [...form.querySelectorAll('.app')];
  const sections = form.querySelectorAll('section');
  const tabs = document.querySelectorAll('nav button');
  const segments = document.querySelectorAll('.segment');
  const alertBox = document.querySelector('[role=alert]');
  const toggle = card => card.querySelector('[type=checkbox]');
  const fields = card => card.querySelectorAll('.fields input:enabled');
  const enabled = () => cards.filter(card => toggle(card).checked);

  function updateCards() {
    for (const card of cards) {
      card.querySelector('.fold').inert = !toggle(card).checked;
    }
    const count = enabled().length;
    document.querySelector('#count').textContent = count + ' enabled';
    sections[0].querySelector('.primary').textContent = count ? 'Continue' : 'Skip for now';
  }

  function show(step) {
    alertBox.textContent = '';
    sections.forEach((section, i) => {
      section.hidden = i !== step;
      for (const item of [tabs[i], segments[i]]) {
        item.classList.toggle('done', i < step);
        item.classList.toggle('live', i === step);
      }
      tabs[i].setAttribute('aria-current', i === step ? 'step' : 'false');
    });
    document.querySelector('#apps').textContent =
      enabled().map(card => card.querySelector('strong').textContent).join(', ') || 'None selected';
    document.querySelector('#mode').textContent =
      form.elements.default_relay_only.value === 'true' ? 'Relay only' : 'Direct';
    sections[step].querySelector('h1').focus();
  }

  const valid = card => [...fields(card)].every(input => {
    if (!input.value.trim()) input.value = '';
    return input.reportValidity();
  });

  function advance(step) {
    if (step > 0 && !sections[0].hidden && !enabled().every(valid)) return;
    show(step);
  }

  function details(card) {
    const body = new URLSearchParams();
    for (const input of fields(card)) {
      if (input.value.trim()) body.set(input.name, input.value.trim());
    }
    return body;
  }

  async function request(url, method, body, timeoutMs = 15000) {
    let response, text = '';
    try {
      response = await fetch(url, {
        method,
        body,
        headers: { 'X-Requested-With': 'XMLHttpRequest' },
        signal: AbortSignal.timeout(timeoutMs),
      });
      if (!response.ok) text = (await response.text()).trim();
    } catch {
      throw new Error('The agent did not respond.');
    }
    if (!response.ok) throw new Error(text || 'The agent did not respond.');
  }

  for (const card of cards) {
    toggle(card).addEventListener('change', updateCards);
    const test = card.querySelector('[data-test-url]');
    if (!test) continue;
    const status = card.querySelector('[role=status]');
    card.addEventListener('input', () => {
      status.textContent = '';
      status.classList.remove('ready', 'error');
    });
    test.addEventListener('click', async () => {
      if (!valid(card)) return;
      test.disabled = true;
      status.classList.remove('ready', 'error');
      status.textContent = 'Testing…';
      try {
        await request(test.dataset.testUrl, 'POST', details(card), 10000);
        if (status.textContent) {
          status.textContent = '✓ Connected';
          status.classList.add('ready');
        }
      } catch (error) {
        if (status.textContent) {
          status.textContent = error.message;
          status.classList.add('error');
        }
      } finally {
        test.disabled = false;
      }
    });
  }

  const main = document.querySelector('main');
  async function save(body) {
    if (main.inert) return;
    main.inert = true;
    try {
      await request('/api/setup', 'PUT', body);
      location.replace('/');
    } catch (error) {
      main.inert = false;
      alertBox.textContent = error.message;
    }
  }

  document.querySelector('#skip')?.addEventListener('click', () => save(new URLSearchParams({skip: true})));
  for (const button of document.querySelectorAll('[data-step]')) {
    button.addEventListener('click', () => advance(Number(button.dataset.step)));
  }
  form.addEventListener('submit', event => {
    event.preventDefault();
    if (sections[2].hidden) return advance(sections[0].hidden ? 2 : 1);
    const body = new URLSearchParams({default_relay_only: form.elements.default_relay_only.value});
    for (const card of cards) {
      const control = toggle(card);
      body.set(control.name, control.checked);
      if (control.checked) details(card).forEach((value, key) => body.set(key, value));
    }
    save(body);
  });
  updateCards();
  show(0);
})();
