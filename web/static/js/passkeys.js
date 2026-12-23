(() => {
  function toBuffer(base64url) {
    const binary = atob(base64url.replace(/-/g, '+').replace(/_/g, '/'));
    return Uint8Array.from(binary, (c) => c.charCodeAt(0)).buffer;
  }

  function toBase64url(buffer) {
    let binary = '';
    for (const byte of new Uint8Array(buffer)) binary += String.fromCharCode(byte);
    return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }

  const decodeIds = (list) => (list || []).map((c) => ({ ...c, id: toBuffer(c.id) }));

  async function post(url, body) {
    const resp = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (resp.redirected) throw new Error('Your session has expired. Please sign in again.');
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok) throw new Error(data.error || 'Something went wrong. Please try again.');
    return data;
  }

  // The browser's own wording for these is long and technical.
  function explain(err) {
    if (err.name === 'NotAllowedError') return 'The request was cancelled or timed out.';
    if (err.name === 'InvalidStateError') return 'This device already has a passkey for your account.';
    return err.message;
  }

  // Runs a ceremony when the form is submitted and reports failure below it.
  function onSubmit(form, ceremony) {
    if (!form) return;
    const msg = document.getElementById('passkey-msg');
    const button = form.querySelector('button[type="submit"]');
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      if (!window.PublicKeyCredential) {
        msg.textContent = 'This browser does not support passkeys.';
        return;
      }
      msg.textContent = '';
      button.disabled = true;
      try {
        await ceremony(form.elements.csrf.value);
      } catch (err) {
        console.error(err);
        msg.textContent = 'Failed: ' + explain(err);
      } finally {
        button.disabled = false;
      }
    });
  }

  onSubmit(document.getElementById('passkey-register-form'), async (csrf) => {
    const { publicKey } = await post('/auth/passkey/register/options', { csrf });
    publicKey.challenge = toBuffer(publicKey.challenge);
    publicKey.user.id = toBuffer(publicKey.user.id);
    publicKey.excludeCredentials = decodeIds(publicKey.excludeCredentials);

    const credential = await navigator.credentials.create({ publicKey });
    const response = credential.response;
    await post('/auth/passkey/register', {
      csrf,
      id: credential.id,
      rawId: toBase64url(credential.rawId),
      type: credential.type,
      response: {
        clientDataJSON: toBase64url(response.clientDataJSON),
        attestationObject: toBase64url(response.attestationObject),
        transports: response.getTransports ? response.getTransports() : [],
      },
    });
    window.location.assign('/auth/passkeys?success=1');
  });

  const loginForm = document.getElementById('passkey-login-form');
  onSubmit(loginForm, async (csrf) => {
    const email = document.getElementById('pk-email').value;
    const { options, temp_token } = await post('/auth/passkey/login/options', { csrf, email });
    const { publicKey } = options;
    publicKey.challenge = toBuffer(publicKey.challenge);
    publicKey.allowCredentials = decodeIds(publicKey.allowCredentials);

    const assertion = await navigator.credentials.get({ publicKey });
    const response = assertion.response;
    await post('/auth/passkey/login', {
      csrf,
      temp_token,
      id: assertion.id,
      rawId: toBase64url(assertion.rawId),
      type: assertion.type,
      response: {
        clientDataJSON: toBase64url(response.clientDataJSON),
        authenticatorData: toBase64url(response.authenticatorData),
        signature: toBase64url(response.signature),
        userHandle: response.userHandle ? toBase64url(response.userHandle) : null,
      },
    });
    // The server only ever puts a local path in this field.
    window.location.assign(loginForm.elements.next.value);
  });
})();
