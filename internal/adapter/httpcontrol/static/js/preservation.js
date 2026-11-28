const form = document.querySelector("#approval");
form?.addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = form.querySelector("button");
  const status = document.querySelector('[role="status"]');
  button.disabled = true;
  try {
    const session = await fetch("/api/v1/session", {cache: "no-store"});
    if (!session.ok) throw new Error();
    const {data} = await session.json();
    const response = await fetch("/api/v1/archive-commit/" + form.dataset.key + "/approval", {
      method: "POST",
      headers: {"Content-Type": "application/json", "X-CSRF-Token": data.csrf_token},
      body: JSON.stringify({reason: form.elements.reason.value}),
    });
    if (!response.ok) throw new Error();
    window.location.reload();
  } catch {
    status.textContent = "승인을 기록할 수 없습니다. 현재 장치와 패키지 리비전을 다시 확인하세요.";
    button.disabled = false;
  }
});
