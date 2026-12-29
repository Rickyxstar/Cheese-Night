// A whole Cheese Night in a real browser: eight guests on eight phones, with a
// lost signal, a server crash and some mischief along the way.
//
//   go build -o cheese-night . && node e2e/night.mjs
//
// Needs Playwright with Chromium. Screenshots go to e2e/out.
import { createRequire } from "node:module";
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";

const { chromium } = createRequire(import.meta.url)("playwright");
const root = fileURLToPath(new URL("..", import.meta.url));
const out = join(root, "e2e/out");
mkdirSync(out, { recursive: true });
const data = mkdtempSync(join(tmpdir(), "cheese-"));
const port = 18080, base = `http://localhost:${port}`;

let log = "", server;
async function start() {
  server = spawn(join(root, "cheese-night"), {
    env: { ...process.env, DATA_DIR: data, ADDR: `localhost:${port}`, BASE_URL: base, DEV_MAIL: "1", HOST_NAME: "Ricky", HOST_EMAIL: "ricky@example.com" },
  });
  server.stderr.on("data", (d) => { log += d; });
  for (let i = 0; i < 100; i++) {
    if (await fetch(`${base}/healthz`).then((r) => r.ok, () => false)) return;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`the app didn't start:\n${log}`);
}
const crash = () => new Promise((done) => { server.once("exit", done); server.kill("SIGKILL"); });

const problems = [];
const browser = await chromium.launch();
async function phone(name) {
  const ctx = await browser.newContext({ viewport: { width: 390, height: 780 }, hasTouch: true, isMobile: true, deviceScaleFactor: 2 });
  ctx.setDefaultTimeout(8000);
  const page = await ctx.newPage();
  page.on("pageerror", (e) => problems.push(`${name}: ${e.message}`));
  page.on("console", (m) => { if (m.type() === "error" && !/Failed to load resource/.test(m.text())) problems.push(`${name}: ${m.text()}`); });
  return page;
}
const shot = (page, name) => page.screenshot({ path: join(out, `${name}.png`) });
async function fits(page, what) {
  assert.equal(await page.evaluate(() => innerWidth), page.viewportSize().width, `${what} isn't drawn at phone size`);
  const over = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
  assert.ok(over <= 0, `${what} is ${over}px too wide`);
}
const button = (page, name) => page.getByRole("button", { name });
const link = (page, name) => page.getByRole("link", { name });
const heading = (page, name) => page.getByRole("heading", { level: 1, name }).waitFor();

async function mailFor(email, already) {
  const re = new RegExp(`to=${email.replace(/[.+]/g, "\\$&")} link="?([^"\\s]+)"? code=(\\d{6})`, "g");
  for (let i = 0; i < 100; i++) {
    const all = [...log.matchAll(re)];
    if (all.length > already) return { link: all.at(-1)[1], code: all.at(-1)[2] };
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`no email for ${email}`);
}
async function signIn(name, how) {
  const page = await phone(name), email = `${name.toLowerCase()}@example.com`;
  await page.goto(base);
  await page.getByLabel("Email").fill(email);
  await button(page, "Send my link").tap();
  await heading(page, "Check your email");
  const mail = await mailFor(email, 0);
  if (how === "code") {
    await page.getByLabel(/six-digit/).fill(mail.code);
    await button(page, "Sign in").tap();
  } else {
    await page.goto(mail.link);
    await heading(page, `Hi, ${name}`);
    await button(page, "Sign in").tap();
  }
  await heading(page, "Tonight's table");
  return page;
}

const couples = [
  ["Ricky", "Sam", "Taleggio", "Clothbound cheddar", "Coppa"],
  ["Priya", "Tom", "Aged gouda", "Brie de Meaux", "Prosciutto di Parma"],
  ["Jo", "Alex", "Manchego", "Humboldt Fog", "Soppressata"],
  ["Mina", "Lee", "Comté", "Roquefort", "Finocchiona"],
];
// How everyone feels about each thing, whoever they are. Comté wins.
const taste = { Taleggio: [3, 4, 4, 4], "Clothbound cheddar": [4, 4, 4, 4], Coppa: [3, 4, 4, 3], "Aged gouda": [4, 4, 5, 4], "Brie de Meaux": [4, 4, 4, 5], "Prosciutto di Parma": [4, 4, 5, 4], Manchego: [4, 4, 4, 4], "Humboldt Fog": [5, 3, 3, 4], Soppressata: [4, 3, 4, 4], Comté: [4, 5, 5, 5], Roquefort: [3, 4, 3, 3], Finocchiona: [4, 4, 4, 4] };
const cats = ["Appearance", "Aroma", "Taste", "Mouthfeel"];
const rate = async (page, marks) => { for (const [i, m] of marks.entries()) if (m) await page.getByLabel(`${cats[i]} ${m} out of 5`).tap(); };

try {
  await start();
  const p = {};
  {
    const page = await phone("visitor");
    await page.goto(base);
    await shot(page, "01-sign-in");
    await fits(page, "sign-in");
    await page.getByLabel("Email").fill("stranger@example.com");
    await button(page, "Send my link").tap();
    await heading(page, "Check your email");
    await shot(page, "02-check-email");
    await page.getByLabel(/six-digit/).fill("123456");
    await button(page, "Sign in").tap();
    await page.getByRole("alert").getByText("That didn't work").waitFor();
    await page.context().close();
  }

  // Ricky builds the guest list, then everyone signs in.
  const ricky = p.Ricky = await signIn("Ricky", "link");
  await link(ricky, "Host").tap();
  for (const [a, b] of couples) {
    for (const [name, partner] of [[a, ""], [b, a]]) {
      if (name === "Ricky") continue;
      await ricky.getByLabel("Name").fill(name);
      await ricky.getByLabel("Email").fill(`${name.toLowerCase()}@example.com`);
      if (partner) await ricky.getByLabel("Comes with").selectOption({ label: partner });
      await button(ricky, "Add to the list").tap();
      await ricky.getByText(`${name.toLowerCase()}@example.com`).waitFor();
    }
  }
  await shot(ricky, "03-host-before");
  await fits(ricky, "host");
  await link(ricky, "Join QR code").tap();
  await heading(ricky, "Scan to join");
  await shot(ricky, "04-qr");
  await fits(ricky, "QR");
  await link(ricky, "Done").tap();
  const others = couples.flatMap((c) => c.slice(0, 2)).filter((n) => n !== "Ricky");
  await Promise.all(others.map(async (name, i) => { p[name] = await signIn(name, i % 2 ? "code" : "link"); }));

  for (const [a, , ...brought] of couples) {
    await link(p[a], "Mine").first().tap();
    for (const [i, l] of ["First cheese", "Second cheese", "Meat"].entries()) await p[a].getByLabel(l).fill(brought[i]);
    if (a === "Priya") { await shot(p[a], "05-mine"); await fits(p[a], "mine"); }
    await button(p[a], "Put them on the table").tap();
    await heading(p[a], "Tonight's table");
  }

  // Everyone's phone follows by itself when Ricky opens the scoring.
  await link(ricky, "Host").tap();
  await link(ricky, "Open the scoring").tap();
  await heading(ricky, "Open the scoring?");
  await shot(ricky, "06-confirm-open");
  await fits(ricky, "confirm");
  await button(ricky, "Yes, open scoring").tap();
  await heading(ricky, "Scoring is open");
  await Promise.all(others.map((n) => heading(p[n], "9 left to score")));
  await shot(p.Jo, "07-table");
  await fits(p.Jo, "table");
  assert.equal(await p.Jo.getByText("You brought this").count(), 3);

  // Jo starts one, wanders off, and finds it where it was left.
  const jo = p.Jo;
  await link(jo, /Aged gouda/).tap();
  assert.equal(await jo.getByRole("button").innerText(), "Rate all four to save");
  await rate(jo, [0, 0, 5]);
  await jo.getByLabel(/Private note/).fill("Nutty");
  await shot(jo, "08-half-scored");
  await fits(jo, "score");
  await link(jo, "Finish later, back to the table").tap();
  await link(jo, /Aged gouda.*Finish it/).tap();
  assert.ok(await jo.getByLabel("Taste 5 out of 5").isChecked());
  assert.equal(await jo.getByLabel(/Private note/).inputValue(), "Nutty");

  // The signal drops while saving, then comes back.
  await rate(jo, taste["Aged gouda"]);
  await jo.context().setOffline(true);
  await button(jo, "Save and go to the table").tap();
  await jo.getByRole("alert").getByText("Your ratings are still here").waitFor();
  await shot(jo, "09-offline");
  await jo.context().setOffline(false);
  await button(jo, "Save and go to the table").tap();
  await link(jo, /Aged gouda.*You gave 4\.25/).waitFor();

  // With no signal at all, opening a cheese shows a page that reconnects
  // itself and then opens that cheese.
  await jo.evaluate(() => navigator.serviceWorker.ready);
  await jo.context().setOffline(true);
  await link(jo, /Comté/).tap();
  await heading(jo, "Reconnecting");
  await shot(jo, "09-reconnecting");
  await jo.context().setOffline(false);
  await heading(jo, "Comté");
  await link(jo, "Back to the table").first().tap();
  await heading(jo, "8 left to score");

  // Everyone scores in a different order at the same time, and the app
  // crashes halfway through.
  let saves = 0, crashed = false;
  async function scoreAll(name, offset) {
    const page = p[name], own = couples.find((c) => c.includes(name)).slice(2);
    const todo = Object.keys(taste).filter((i) => !own.includes(i) && !(name === "Jo" && i === "Aged gouda"));
    for (let k = 0; k < todo.length; k++) {
      const item = todo[(k + offset) % todo.length];
      await link(page, new RegExp(item)).tap();
      await heading(page, item);
      await rate(page, taste[item]);
      if (++saves === 30) { await crash(); crashed = true; await start(); }
      for (let tries = 0; ; tries++) {
        await button(page, "Save and go to the table").tap();
        const ok = await Promise.race([page.waitForURL(`${base}/`).then(() => true), page.getByRole("alert").waitFor().then(() => false)]);
        if (ok) break;
        assert.ok(tries < 8, `${name} couldn't save ${item}`);
        await page.waitForTimeout(300);
      }
    }
    await heading(page, "All scored");
  }
  await link(ricky, "Table").tap();
  await Promise.all(["Ricky", ...others].map((n, i) => scoreAll(n, i)));
  assert.ok(crashed);

  // Cheating from the browser console gets nowhere.
  const cheat = (page, path, body) => page.evaluate(async ([path, body]) => (await fetch(path, { method: "POST", body: new URLSearchParams(body) })).status, [path, body]);
  const own = await jo.locator("li", { hasText: "Manchego" }).locator(".dot").innerText();
  assert.equal(await cheat(jo, `/items/${own}`, { appearance: 5, aroma: 5, taste: 5, mouthfeel: 5 }), 403);
  assert.equal(await cheat(jo, "/host/phase/share", {}), 404);
  const snoop = (page, path) => page.evaluate(async (path) => (await fetch(path)).text(), path);

  // Ricky closes and announces. Guests' phones say to watch the TV.
  await link(ricky, "Host").tap();
  await heading(ricky, "Scoring is open");
  assert.equal(await ricky.getByText("9/9").count(), 8);
  await shot(ricky, "10-host-scoring");
  await link(ricky, "Close the scoring").tap();
  await button(ricky, "Yes, close scoring").tap();
  await heading(ricky, "Ready for the results?");
  await shot(ricky, "11-reveal-start");
  await Promise.all(others.map((n) => heading(p[n], "Eyes on the TV")));
  await shot(jo, "12-guest-waits");
  await fits(jo, "wait");
  for (const path of ["/", "/state", "/mine", "/reveal?step=4"]) assert.doesNotMatch(await snoop(jo, path), /Best|Winning|4\.75|Final scores/);
  assert.equal(await cheat(jo, `/items/1`, { appearance: 1, aroma: 1, taste: 1, mouthfeel: 1 }), 409);

  const steps = [["Start with the meats", "Prosciutto di Parma", "4.25"], ["Second place cheese", "Aged gouda", "4.25"], ["And the best cheese is", "Comté", "4.75"], ["The winning couple", "Priya and Tom", "12.75"]];
  // Gouda and brie both average 4.25, so taste puts the gouda second and the brie third.
  steps.splice(1, 0, ["Third place cheese", "Brie de Meaux", "4.25"]);
  for (const [i, [next, name, score]] of steps.entries()) {
    await link(ricky, next).tap();
    await heading(ricky, name);
    await ricky.locator(".score").getByText(score).waitFor();
    await shot(ricky, `13-reveal-${i + 1}`);
    await fits(ricky, `reveal ${i + 1}`);
  }
  await link(ricky, "Back").tap();
  await heading(ricky, "Comté");
  await link(ricky, "The winning couple").tap();
  await jo.getByRole("heading", { name: "Eyes on the TV" }).waitFor();
  await button(ricky, "Share with everyone").tap();
  await heading(ricky, "Final scores");
  await Promise.all(others.map((n) => heading(p[n], "Final scores")));
  await jo.locator("li", { hasText: "Comté" }).getByText("4.75").waitFor();
  await jo.screenshot({ path: join(out, "14-final-scores.png"), fullPage: true });
  await fits(jo, "results");

  // The narrowest phone people still use, with awkward names.
  const small = p.Priya;
  await small.setViewportSize({ width: 320, height: 568 });
  await small.reload();
  await fits(small, "results at 320px");
  assert.deepEqual(problems, []);
  console.log(`The night went well: ${saves} scorecards, one crash, no lost scores.`);
} catch (e) {
  for (const [i, ctx] of browser.contexts().entries()) for (const page of ctx.pages()) await shot(page, `failed-${i}`).catch(() => {});
  console.error(e, problems, log.split("\n").filter((l) => /ERROR|panic/.test(l)).join("\n"));
  process.exitCode = 1;
} finally {
  await browser.close();
  if (server && server.exitCode === null) await new Promise((done) => { server.once("exit", done); server.kill(); });
  rmSync(data, { recursive: true, force: true });
}
