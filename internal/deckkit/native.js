// The page that lets the tool's own app in (native.go).
const form = document.querySelector('form'), button = form.querySelector('button'), says = form.querySelector('[role=status]');

form.addEventListener('submit', async event => {
  event.preventDefault();
  button.disabled = true;
  button.textContent = '正在登录…';
  try {
    const answer = await fetch(form.action, { method: 'POST', body: new URLSearchParams(new FormData(form)) });
    if (answer.status === 401) { location.reload(); return; } // to sign in, and back here
    const { url, error } = await answer.json();
    if (!answer.ok) throw new Error(error);
    // Not every browser opens an app by itself; the link works in all of them.
    const link = Object.assign(document.createElement('a'), { className: 'dk-btn primary', href: url, textContent: '回到 App' });
    button.replaceWith(link);
    form.querySelector('h1').textContent = `已允许「${form.elements.device.value}」登录`;
    says.textContent = 'App 没有自己打开，就点上面的按钮。';
    link.focus();
    location.href = url;
  } catch (error) {
    button.disabled = false;
    button.textContent = '允许';
    says.textContent = error instanceof TypeError ? '网络不通，再点一次。' : error.message || '没有成功，再点一次。';
  }
});
