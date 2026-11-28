# The console before the redesign

Screenshots of the web console as it was before the redesign, taken from the demo fleet:
the wall, one desktop's focused view and the empty state, at phone (390 px), tablet (820 px)
and desktop (1440 px) widths, each with the system set to light and to dark.

To take them again:

```sh
ADF_UI_SHOTS="$PWD/docs/console/before" go test ./internal/console -run UIScreenshots -count=1
```

What they show:

- The console has one dark theme; the light and dark pictures match.
- On the wall at medium size, a long desktop name pushes its CPU and RAM figures past the
  tile's edge (see `checkout-test` in `wall-desktop-light.jpg`).
