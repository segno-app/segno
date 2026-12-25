/* The Apps menu closes with Escape and with a click beside it. It opens without this script. */
{
  const menu = document.querySelector('.menu'), title = menu.querySelector('summary');
  document.addEventListener('click', e => { if (!menu.contains(e.target)) menu.open = false; });
  menu.addEventListener('focusout', e => { if (e.relatedTarget && !menu.contains(e.relatedTarget)) menu.open = false; });
  document.addEventListener('keydown', e => { if (e.key === 'Escape' && menu.open) { menu.open = false; title.focus(); } });
}
