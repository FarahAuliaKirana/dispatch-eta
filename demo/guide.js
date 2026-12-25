// The guide shown on the first visit. Each step points at one thing and moves
// on by itself once the visitor has done it. Next does it for them: with `press`
// it clicks the thing pointed at. Steps with `hold` stop the traffic,
// so there is time to read before the cab arrives.
const GUIDE = [
  { title: 'See how a cab gets picked', next: 'Start the guide', skip: 'Explore on my own',
    text: 'You ask for a ride, a matching service picks the cab, and a trained model predicts the pickup time. Both are really running; the cabs and streets are a simulation. The guide takes about two minutes.' },
  { at: '#places button', press: true, title: 'Where are you?', text: 'Press <b>Next</b> to be picked up at Times Square, or click it yourself.', done: () => mine },
  { at: '#places button:nth-child(2)', press: true, title: 'Where do you want to go?', text: 'Press <b>Next</b> to go to Grand Central. That sends the request for a cab.', done: () => mine && mine.cab && $('cands').children.length },
  { at: '#why', hold: true, needsRide: true, title: 'Why this cab?',
    text: 'These are the free cabs near you, sorted by predicted pickup time. The fastest one gets the ride, even if another is closer. Grey cabs on the map already have a rider.' },
  { at: '#reject', press: true, hold: true, needsRide: true, title: 'The driver can refuse', text: 'Press <b>Next</b> to have this driver say no. The service then asks the next cab.', done: () => mine && mine.no.size && mine.cab },
  { at: '#rush', press: true, title: 'More riders than cabs', text: 'Now the hard case: 12 riders, but only 8 cabs. Press <b>Next</b> to start the rush hour.', done: () => rush },
  { at: '#scene', title: 'Watch the steps', text: 'Instead of first come, first served, requests are collected for up to 5 seconds and matched together. This takes about a minute. You can wait for the result or press <b>Next</b>.', done: () => !rush },
  { at: '#more', title: 'What a whole shift shows', text: 'Some things take longer than a few minutes on a map. Open <b>Driver pay</b> to see which rules help the lowest-paid drivers, and <b>Spot the favourite</b> to find a driver who secretly gets more rides.' },
  { title: 'Now try it yourself', next: 'Explore', text: 'Click any street to be picked up there, then click where you want to go. Your cab picks you up and takes you to the destination. New riders keep appearing every few seconds, like in a real city. The <b>?</b> button brings this guide back.' },
];
let guideAt = -1;
const holding = () => guideAt >= 0 && !!GUIDE[guideAt].hold;

function guideTo(n) {
  document.querySelectorAll('.spot').forEach((e) => e.classList.remove('spot'));
  guideAt = n < GUIDE.length ? n : -1;
  $('guide').hidden = guideAt < 0;
  if (guideAt < 0) { try { localStorage.setItem('guide', 'seen'); } catch { /* private mode */ } return; }
  const g = GUIDE[n];
  if (g.at === '#why') $('why').open = true;
  else if (innerWidth <= 760) $('why').open = false; // keeps the buttons below it on screen
  $('guideStep').textContent = g.at ? `Step ${n} of ${GUIDE.length - 2}` : '';
  $('guideTitle').textContent = g.title;
  $('guideText').innerHTML = g.text; // fixed texts from the list above
  $('guideNext').disabled = false; $('guideNext').textContent = g.next || 'Next';
  $('guideSkip').hidden = n === GUIDE.length - 1; $('guideSkip').textContent = g.skip || 'Skip the guide';
  if (g.at) document.querySelector(g.at).classList.add('spot');
  placeGuide();
}

// Beside the thing it talks about; on phones the style sheet places it.
function placeGuide() {
  const g = GUIDE[guideAt], box = $('guide');
  box.className = g.at ? 'beside' : '';
  box.style.left = box.style.top = '';
  if (!g.at || innerWidth <= 760) return;
  const it = document.querySelector(g.at).getBoundingClientRect(), panel = document.querySelector(g.at).closest('section').getBoundingClientRect();
  const right = panel.left > innerWidth / 2;
  box.classList.add(right ? 'left-of' : 'right-of');
  box.style.left = `${right ? panel.left - box.offsetWidth - 18 : panel.right + 18}px`;
  box.style.top = `${Math.max(16, Math.min(it.top + Math.min(it.height, 60) / 2 - 34, innerHeight - box.offsetHeight - 16))}px`;
}

function guideTick() {
  if (guideAt < 0) return;
  const g = GUIDE[guideAt];
  if (g.needsRide && !mine) guideTo(GUIDE.findIndex((s) => s.at === '#rush')); // cancelled, or nobody was left to ask
  else if (g.done && g.done()) guideTo(guideAt + 1);
  else placeGuide();
}

function startGuide() {
  $('guideNext').onclick = () => {
    const g = GUIDE[guideAt];
    if (!g.press) return guideTo(guideAt + 1);
    $('guideNext').disabled = true; // until guideTick sees that it is done
    $('guideNext').textContent = 'One moment…';
    document.querySelector(g.at).click();
    const at = guideAt;
    setTimeout(() => { if (guideAt === at) guideTo(at); }, 10000); // no answer: offer it again
  };
  $('guideSkip').onclick = () => guideTo(GUIDE.length);
  $('help').onclick = async () => { if (rush) $('rush').click(); await cancelMine(); guideTo(0); };
  let seen = null;
  try { seen = localStorage.getItem('guide'); } catch { /* private mode */ }
  if (!seen) guideTo(0);
}
