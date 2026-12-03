# Plugin screen navigation

A plugin with the `screens` capability can contribute document-backed screens
under `ether.contributes.screens`. A navigation screen opens the document at
`pages.index`. Omit `placement` to use the default `navigation`, or set it to
`hidden` to make the screen reachable only through a navigate action.

To use a library's navigation slot in Vela, set `libraryKind` to the key of one
of the same plugin's `ether.contributes.mediaKinds`. Each kind can be bound to
one screen, and that screen must use navigation placement. For example, a plugin
that declares the `game` kind can contribute:

```json
{
  "id": "games",
  "title": "Games",
  "placement": "navigation",
  "libraryKind": "game",
  "pages": {"index": "screens/games.json"}
}
```

When the kind has an active library that is published to Vela and visible to the
viewer, the screen entry in Vela bootstrap has a `library` property such as
`"library": "42"`. The value is the same decimal string as the library's `id`
in `GET /vela/v0/libraries`. Vela opens the screen from the library's navigation
slot, using the viewer's existing order and hidden state. The library remains
published for browsing, title pages, search and launches.

If the library is missing, unpublished or inaccessible to the viewer, Ether
omits `library` and the screen remains a standalone navigation entry.
