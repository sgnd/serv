const list = document.getElementById("list");
const status = document.getElementById("status");

async function load() {
  const res = await fetch("/list");
  const lines = (await res.text()).split("\n").filter(Boolean);
  list.replaceChildren(...lines.map((line) => {
    const [time, sender, ...words] = line.split(" ");
    const item = document.createElement("li");
    item.textContent = `${words.join(" ")} (${sender.slice(0, 8)}, ${new Date(time * 1000).toLocaleString()})`;
    return item;
  }));
}

document.getElementById("form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const input = document.getElementById("message");
  status.textContent = "Writing to the chain…";
  const res = await fetch("/sign", { method: "POST", body: input.value });
  status.textContent = res.ok ? "Signed." : `Not signed: ${await res.text()}`;
  if (res.ok) input.value = "";
  load();
});

load();
