// Two things that a static site without a generator needs. Everything else works without this file.

// The guide was one page once, and an address such as /#recover is in bookmarks, in installed programs and in files that they wrote.
// So an address that this page does not have leads to the page that has it. A test compares this list with the pages.
const PLACES = {
  "index.html": "a-failure a-group a-job a-schedule begin concepts fit how introduction parts setup status what who why wont",
  "getting-started.html": "example example-check example-job example-patch example-plan example-run first-agent first-agent-config first-ca first-group " +
    "first-lease first-need first-next first-packages first-run first-schedule first-server first-server-config getting-started pair " +
    "patching second-machine",
  "jobs.html": "abort after-a-boot after-the-lease apply around closing-check contract early exit-codes facts first-script group-changes " +
    "group-config groups jobs lease-rules meanwhile normal-night one-at-a-time other-system out-of-service reboots remote-limit retry " +
    "stable step-keys steps three-windows units",
  "using.html": "bad-night by-hand coming-up find-by-fact first-upkeepctl freezes good-night last-change new-schedule page page-agents page-others " +
    "page-runs pause-until roles root-on-the-server schedule-file schedules server-zone upkeepctl using using-commands using-schedules",
  "running.html": "agent apply-server backup by-program certificates copied install kept keys machine-keys machines metrics move-server need " +
    "no-success older packages pem removing rename replace-ca retire revoke running server server-agent server-crl spare-key " +
    "three-steps upgrades versions watching",
  "access.html": "access audit-log browser-certificate first-token journal keep-journal leaves port-443 safe second-factor security sign-in token " +
    "waysin",
  "trouble.html": "after-a-quarantine agent-status agent-trouble alerts blocked-otherwise break-in by-alert deferred ends-a-block failed-night " +
    "failed-unblocked failures going-on gone-for-good hold-back lost machine-broken-into metrics-missing no-lease not-connected " +
    "not-working one-key-twice reboot-trouble rebuilt recover restore restored server-broken-into server-down",
  "reference.html": "api api-examples check-config commands config machine machine-exit-codes reference refused results schedule-commands " +
    "schedule-results server-commands server-config settings states the-api words",
  "from-0.1.0.html": "back-to-0-1-0 from-0-1-0 upgrade",
};

function goOn() {
  const id = location.hash.slice(1);
  if (!id || document.getElementById(id)) return;
  const page = Object.keys(PLACES).find((p) => PLACES[p].split(" ").includes(id));
  if (page) location.replace(page + "#" + id);
}

// On a narrow screen the contents are a bar that unfolds, see guide.css. On a wide one they always stand beside the text.
const contents = document.querySelector(".toc details");
const narrow = matchMedia("(max-width:1099px)");
const fold = () => { contents.open = !narrow.matches; };
narrow.addEventListener("change", fold);
contents.addEventListener("click", (e) => { if (e.target.closest("a")) fold(); });
fold();

// all.html has every page in one, to search and to print. It reads the pages, so there is no second copy of them.
async function joinAll(into) {
  const links = [...document.querySelectorAll(".toc a")], pages = links.map((a) => a.getAttribute("href"));
  const status = into.querySelector("[role=status]");
  status.textContent = "Loading every page of the guide.";
  try {
    const texts = await Promise.all(pages.map(async (p) => {
      const answer = await fetch(p);
      if (!answer.ok) throw new Error(p + ": " + answer.status);
      return answer.text();
    }));
    const all = texts.map((text, n) => {
      const page = new DOMParser().parseFromString(text, "text/html"), main = page.querySelector("main");
      const title = main.querySelector("h1");
      title.id ||= pages[n];
      links[n].setAttribute("href", "#" + title.id);
      links[n].after(page.querySelector(".toc ol ol"));
      main.querySelector("footer").remove();
      for (const a of main.querySelectorAll("a[href]")) {
        const [page, id] = a.getAttribute("href").split("#");
        if (id && (page === "" || pages.includes(page))) a.setAttribute("href", "#" + id);
      }
      return [...main.childNodes];
    });
    into.replaceChildren(...all.flat());
    await document.fonts.ready; // or the text moves after the scroll
    if (location.hash) document.getElementById(location.hash.slice(1))?.scrollIntoView({ behavior: "instant" });
  } catch (e) {
    status.textContent = "The pages could not be read: " + e.message + ". Each of them is in the list of contents.";
  }
}

const all = document.getElementById("all");
if (all) joinAll(all);
else {
  addEventListener("hashchange", goOn);
  goOn();
}
