# The console after the redesign

The same demo fleet as [../before](../before/README.md), at phone (390 px), tablet (820 px)
and desktop (1440 px) widths. The console is dark only.

- `wall-*`: every desktop. Each label has two lines: the name (cut with an ellipsis, in full
  on hover) and CPU/RAM, which are never cut; then the state, the latest action and its age.
  On narrow tiles the figures drop their "CPU" and "RAM" words.
- `wall-small-*`: the small wall size, where the figures are compact.
- `notes-*`: an ordinary note and an error note.
- `focus-*`, `control-*`: one desktop, watched and taken over.
- `empty-*`: no desktops yet.

What changed: corners are 2px everywhere; a desktop an agent is using has a 1px amber line
with a 1px dark edge outside it, and no glow (red when you have control); notes are flat;
the phone header scrolls away and the filters wrap; tablet headers take two rows; feed
times read "40 s ago"; faint text meets 4.5:1 contrast.

To take them again (the folder must be an absolute path):

```sh
ADF_UI_SHOTS="$PWD/docs/console/after" go test ./internal/console -run UIScreenshots -count=1
```
