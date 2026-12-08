# Live calibration (PS5 Pro, firmware 14400005, system language Russian, 2026-12-08)

Done through the plugin's own tools (ps5_home, ps5_press, ps5_screenshot); every step checked on a screenshot.

## Path to search

From `ps5_home` (focus lands on the first tile of the games row):

1. `up` — focus on the "Games" tab.
2. `right`, `right` — focus on the search icon (top right).
3. `cross` (wait ~1.5 s) — the search screen opens; focus on the search field (bordered).
4. `cross` (wait ~2 s) — the on-screen keyboard opens.

The old default `triangle, cross` was wrong: it went into Settings.

## On-screen keyboard

Always opens on the **Russian** layout with focus on **Е**. `r3` cycles the layout: Ру → ABC → @#:.
After one `r3` the ABC layout shows with focus on **H**.

Shortcuts shown on the keyboard: `l2` shift, `r3` layout, `triangle` space, `square` backspace,
`l1`/`r1` cursor left/right, `r2` Done.

Edges: `up` from the top row LEAVES the keyboard (focus goes to the tabs, the keyboard closes). Never press past an
edge: routes must be exact. Horizontal edges were not tested.

### ABC (4 rows × 11), focus starts at H = (row 2, col 5)

```
row 0:  1 2 3 4 5 6 7 8 9 0 @
row 1:  q w e r t y u i o p #
row 2:  a s d f g h j k l " /     (" becomes ' in lowercase)
row 3:  z x c v b n m - _ ? !     (- _ become , . in lowercase)
```

The first letter is typed capitalised (auto-shift), the rest lowercase; positions do not move.

### Ру (5 rows × 10), focus starts at Е = (row 2, col 4)

```
row 0:  ! " # ; % : ? * ( )
row 1:  Ё @ $ ^ & / _ + Х Ъ
row 2:  Й Ц У К Е Н Г Ш Щ З
row 3:  Ф Ы В А П Р О Л Д Ж
row 4:  Я Ч С М И Т Ь Б Ю Э
```

Verified: "Fortnite" typed by route from H — `r3`, then per letter the shortest arrows and `cross` — came out exact.

## After typing

- Results appear under the keyboard while typing.
- `r2` (Done) closes the keyboard; focus lands on the **first result** of the "Games" row.
  An installed game shows "Установленные" under its name; Store items show a price or "Бесплатно".
- `cross` on a result opens the **game page**, focus on **Играть** (Play).
- `cross` on Играть launches (or returns to) the game.

So: launch = search path → type → `r2` → check the first result is the right installed game (screenshot) →
`cross` → check the game page title (screenshot) → `cross`.

## Second round (same evening)

### Home focus is NOT fixed

`ps5_home` returns to the home screen with the focus where it was last (after a game: on the settings icon), so a
fixed path from home is wrong — that is how the first launch ended up in Settings → Network. Robust path:

`up` ×6 (clamps at the top bar), `left` ×6 (clamps at the "Игры" tab), `right` ×2 (search icon), `cross` (search
screen, focus on the field), `cross` (keyboard). Verified from the settings icon and from the media home.

### Presses can get lost when sent fast

With the default pause one `right` out of ~33 presses was lost ("netflix" came out "Netfkuz"). With `wait_ms` 350
after every press, "lofi" (19 presses) came out exact. Type with ≥350 ms per press and always check the field on a
screenshot; fix with `square` (backspace).

### Keyboard details

- Reopening the keyboard over existing text: Russian layout, focus on Е, and the **lowercase Russian layout is
  different** — row 0 becomes digits `1 2 3 4 5 6 7 8 9 0`, row 1 becomes `ё ' , . ? ! - = х ъ`. Rows 2–4 keep the
  letters.
- A suggestion line above the keys ("R1 Netflix") accepts the completion with `r1`.
- The search screen remembers its tab ("Игры" / "Мультимедиа" / "Игроки"); `l1`/`r1` switch tabs (outside the
  keyboard). Games are in "Игры"; apps in "Мультимедиа".

### Media

- "Мультимедиа" home row: YouTube, Netflix, Spotify, Plex; more in the media hub row (prime video, MEGOGO, Apple TV,
  Twitch, Spotify, "Все приложения").
- Search in the "Мультимедиа" tab finds **apps only** ("Искать приложения"): typing "Netf" → the Netflix app; `r2`,
  `cross` → its page with **Начать**; `cross` → Netflix starts.
- **YouTube and Netflix show a black picture over Remote Play** (Sony's DRM rule), both the app and its menus.
  Navigation inside them is blind.
- **"Место поиска: YouTube"**: for a query with no app match the search offers YouTube as a search place. `down`,
  `cross` hands the query to YouTube (black over Remote Play; whether it opens YouTube's own results for the query
  needs a look at the TV).
- App pages show content rows (e.g. "Netflix: Trending") that may deep-link into the app — untested.

### YouTube by query — CONFIRMED on the TV

Search ("Мультимедиа" tab) → type the query → `r2` → `down` → `cross` on "Место поиска: YouTube" → YouTube opens
**its own search results for the query** ("Результаты поиска по запросу …"), focus on the first video →
`cross` plays it. The YouTube part is blind over Remote Play (black picture), so the assistant should say what it
did and let the person confirm. Results rows: first row videos (→ next video), sidebar on the left.

### Netflix by title — CONFIRMED on the TV (blind, the person's photos as eyes)

New Netflix TV UI (2026): top menu `🔍 Home Series Films My Netflix`; the white pill is the current page, NOT the
focus — after the profile loads the focus is on **Play** of the hero (a `cross` there starts it).

1. Launch: PS5 search ("Мультимедиа") → "netf" → `r2` → `cross` (app page) → `cross` (Начать). Wait ≥8 s.
2. "Choose a profile": vertical list, focus on the LAST profile (Kids); `up` ×4 → first profile; `cross`. Wait ≥8 s.
3. `up` (focus to the top menu, on Home), `left` (🔍), `cross` → search.
4. Netflix keyboard, focus on **a**, 6 columns; `triangle` space, `square` backspace:
   ```
   a b c d e f
   g h i j k l
   m n o p q r
   s t u v w x
   y z 1 2 3 4
   5 6 7 8 9 0
   ```
   "stranger" by route at 400 ms per press came out exact.
5. Below the keyboard: suggested titles ("Stranger Things" first). `down` past the last key row → first suggestion,
   `cross` → results for that title; `right` → first result; `cross` → the title page, focus on **Resume/Play**;
   `cross` plays.
