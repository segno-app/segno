# Segno homepage

Static pages without a build step: the homepage `index.html`, a page for each app (`android.html`, `mac.html`, `linux.html`,
`windows.html`, `web-player.html`), and `server.html` about managing Segno in the browser. To look at it locally, run
`python3 -m http.server` here.

Vercel serves this folder as it is (the project's root directory is `homepage`). A push to `main` updates the site when it
changes something here; `vercel.json` skips the others, except when it cannot find the last deployed commit any more.

- `shots/<album>-<device that plays>-<device shown>.webp` and `clients/<app>-<view>.webp` are screenshots of the real apps,
  playing invented albums from a test server. The five albums at the top and their covers are drawn for this page
  (as code in `index.html`), and so are the others in the pictures.
- `style.css` holds what all pages share: colours, type, header, footer, buttons, windows, phones. CSS for one page stands in
  that page. `site.js` only closes the Apps menu. Header and footer are repeated in every page: change them in all seven.
- Each app has a colour of its own, set in the lines `.android{--h…}` to `.server{--h…}` in `style.css`.
- The downloads of each app stand in the line below the comment "The download" near the end of its page. The Mac, Linux and
  Windows pages link to the files of one version of segno-desktop: change the version there with every release. The
  Android page gets the same once that app has a release.
- `covers/kites-*.webp` are the three covers of the finder on `server.html`.
- What the page says about Segno comes from the requirements of Segno and its apps, and the install steps from Segno's
  README. Change it with them.
- `fonts/` has Red Hat Display and Red Hat Text with their licence (`OFL.txt`), the Latin letters only. The pages load nothing
  from other sites.
