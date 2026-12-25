// "Driver pay" and "Spot the favourite". Both only show up over whole shifts, so
// they are not played on the map: the numbers were simulated beforehand and
// come from findings.json (tools/build_findings.py).
let findings = null, round = -1, right = 0, played = 0;
const usd = (v) => `$${v.toFixed(2)}`;
const el = (tag, cls, text = '') => Object.assign(document.createElement(tag), { className: cls, textContent: text });

async function openLab(tab) {
  $('lab').querySelectorAll('[data-tab]').forEach((b) => b.setAttribute('aria-pressed', b.dataset.tab === tab));
  $('pay').hidden = tab !== 'pay';
  $('fav').hidden = tab !== 'fav';
  if (!$('lab').open) $('lab').showModal();
  $('lab').scrollTop = 0;
  if (!findings) {
    try {
      const res = await fetch('findings.json');
      if (!res.ok) throw new Error(res.status);
      findings = await res.json();
    } catch { $('labError').hidden = false; return; }
    $('labError').hidden = true;
    showPay();
    nextRound();
  }
}

// ---- driver pay
function showPay() {
  const fair = $('fair').checked, moves = [...document.getElementsByName('move')];
  const row = (move, f) => findings.pay.find((r) => r.move === move && r.fair === f);
  const now = row(+moves.find((m) => m.checked).value, fair), base = row(0, false), pick = row(50, true);
  const low = now.low - base.low, mean = now.mean - base.mean, wait = Math.round(now.wait) - Math.round(base.wait);
  const sign = (v) => (v > 0 ? '+' : '−');
  for (const [key, value, was, change, good] of [
    ['low', usd(now.low), usd(base.low), Math.abs(low) < 0.05 ? '' : `${sign(low)}${usd(Math.abs(low))}`, low > 0],
    ['mean', usd(now.mean), usd(base.mean), Math.abs(mean) < 0.05 ? '' : `${sign(mean)}${usd(Math.abs(mean))}`, mean > 0],
    ['wait', mmss(now.wait), mmss(base.wait), Math.abs(wait) < 5 ? '' : `${sign(wait)}${Math.abs(wait)} s`, wait < 0]]) {
    const tr = $(`pay-${key}`), diff = tr.querySelector('.change');
    tr.querySelector('.was').textContent = was;
    tr.querySelector('.now').textContent = now === base ? '–' : value;
    diff.textContent = change || (now === base ? '' : 'same');
    diff.classList.toggle('good', !!change && good);
    diff.classList.toggle('bad', !!change && !good);
  }
  $('verdict').textContent = now === base ? 'This is today: the fastest cab gets the ride, and nobody is told to move.'
    : now.move === 0 ? 'Low-paid drivers get more of the rides near them, but riders wait as long as before.'
    : !fair ? `Cabs are now closer to the riders, so riders wait less and low-paid drivers get more rides. The extra miles cost the average driver ${mean > -0.05 ? 'almost nothing' : `${usd(-mean)} an hour`}.`
    : now === pick ? `Our pick: a low-paid driver earns ${(now.low / base.low).toFixed(1)} times as much, and the average driver loses only ${usd(-mean)} an hour. At 75% the low-paid would get ${usd(row(75, true).low - now.low)} more, but the average driver would lose ${usd(base.mean - row(75, true).mean)}.`
    : now.move === 25 ? `A low-paid driver earns ${(now.low / base.low).toFixed(1)} times as much, and it costs the average driver nothing. With half of the drivers they gain ${usd(pick.low - now.low)} more.`
    : now.move === 75 ? `Low-paid drivers earn the most here, ${usd(now.low - pick.low)} more than with half. The average driver pays for it with ${usd(-mean)} an hour instead of ${usd(base.mean - pick.mean)}.`
    : `No better for low-paid drivers than 75%, and the average driver loses ${usd(-mean)} an hour.`;
}

// ---- spot the favourite
const letter = (i) => 'ABCDEF'[i];
function nextRound() {
  const { lineups } = findings.favourites;
  round = round < 0 ? Math.floor(Math.random() * lineups.length) : (round + 1) % lineups.length;
  const l = lineups[round], most = Math.max(...l.orders);
  $('lineup').replaceChildren(...l.orders.map((n, i) => {
    const b = el('button', ''), bar = el('i', '');
    bar.style.width = `${100 * n / most}%`;
    const track = el('span', 'track');
    track.append(bar);
    b.append(el('b', '', `Driver ${letter(i)}`), track, el('span', 'n', `${n} orders`), el('em', ''));
    b.onclick = () => guess(i);
    return b;
  }));
  $('proof').hidden = true;
  $('ask').textContent = 'Who is it? Pick a driver.';
}

function guess(i) {
  const f = findings.favourites, l = f.lineups[round], it = l.favourite, ok = i === it;
  played++;
  right += ok;
  [...$('lineup').children].forEach((b, k) => {
    b.disabled = true;
    b.classList.toggle('it', k === it);
    b.lastChild.textContent = k === it ? (ok ? 'Favoured, you found it' : 'Favoured') : k === i ? 'Your pick, innocent' : '';
  });
  $('ask').textContent = `${ok ? 'Right' : 'No'}, it was driver ${letter(it)}. You have ${right} of ${played} right.`;
  const won = l.log.find((c) => c.won), best = l.log[0], late = Math.round(won.eta) - Math.round(best.eta);
  $('proofText').textContent = `Driver ${letter(it)} got this ride although another free cab was ${late} s faster. The service never passes over a faster free cab, so one order like this is proof. It happened in ${l.breaks[it]} of this driver's ${l.orders[it]} orders and never with the other five.`;
  const slowest = l.log.at(-1).eta;
  $('proofLog').replaceChildren(...l.log.map((c) => {
    const li = el('li', c.won ? 'won' : c === best ? 'skipped' : ''), track = el('span', 'track'), bar = el('i', '');
    bar.style.width = `${100 * c.eta / slowest}%`;
    track.append(bar);
    li.append(el('span', '', `${c.km.toFixed(2)} km`), track, el('span', 'n', mmss(c.eta)), el('em', '', c.won ? `Driver ${letter(it)}, sent` : c === best ? 'Skipped' : ''));
    return li;
  }));
  $('odds').textContent = `Order counts are a poor clue: always naming the driver with the most orders is right in ${Math.round(f.most_orders_is_right_pct)}% of such line-ups, a blind guess in 17%. The log exposes all ${f.log_found} favoured drivers and ${f.log_wrongly_accused || 'no'} innocent ones.`;
  $('proof').hidden = false;
  $('nextRound').focus({ preventScroll: true });
}

for (const b of document.querySelectorAll('[data-tab]')) b.onclick = () => openLab(b.dataset.tab);
$('labClose').onclick = () => $('lab').close();
$('lab').onclick = (e) => { if (e.target === $('lab')) $('lab').close(); }; // the backdrop
$('fair').onchange = showPay;
for (const m of document.getElementsByName('move')) m.onchange = showPay;
$('ourPick').onclick = () => { $('fair').checked = true; document.querySelector('[name=move][value="50"]').checked = true; showPay(); };
$('nextRound').onclick = () => { nextRound(); $('lab').scrollTop = 0; $('lineup').firstChild.focus({ preventScroll: true }); };
