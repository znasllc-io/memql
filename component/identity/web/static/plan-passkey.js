// This control runs on the registered RP's origin. The client prepares the public
// challenge while the plan is visible. Only a press here starts WebAuthn.
(() => {
  "use strict";
  const parentOrigin = document.body.dataset.parentOrigin;
  if (window.parent === window || !parentOrigin) return;
  const button = document.querySelector("button");
  const send = (phase, data = {}) => parent.postMessage({ type: "meli:plan-passkey", phase, ...data }, parentOrigin);
  let options;
  window.addEventListener("message", (event) => {
    if (event.source !== parent || event.origin !== parentOrigin || event.data?.type !== "meli:prepare-passkey" || options) return;
    try {
      const publicKey = event.data.publicKey;
      if (!publicKey || publicKey.rpId !== location.hostname || publicKey.userVerification !== "required") throw Error();
      options = PublicKeyCredential.parseRequestOptionsFromJSON(publicKey);
      if (!navigator.credentials?.get) throw Error();
      button.disabled = false;
      send("ready");
    } catch {
      send("unavailable");
    }
  });
  button.addEventListener("click", async () => {
    if (!options || button.disabled) return;
    button.disabled = true;
    send("started");
    try {
      const credential = await navigator.credentials.get({ publicKey: options });
      if (!credential) throw new DOMException("No credential", "NotAllowedError");
      const data = JSON.parse(new TextDecoder().decode(credential.response.clientDataJSON));
      if (!data.crossOrigin || data.topOrigin !== parentOrigin) { send("unavailable"); return; }
      send("credential", { credential: credential.toJSON() });
    } catch (error) {
      send(error?.name === "NotAllowedError" ? "cancelled" : "unavailable");
    }
  });
})();
