# librarySync

An OpenSubsonic extension for clients that keep a copy of the library. They load it once as a file, and get what changes from then on. Favorites, ratings and plays go the other way, over the same websocket.

IDs are the ones of the Subsonic API, so everything else keeps working as usual. The extension only covers what is needed for lists, sorting, searching, and the pages of albums and artists.

## detecting it

`getOpenSubsonicExtensions` lists `{"name": "librarySync", "versions": [1]}`. New columns, tables, message types and fields can be added within a version, so ignore what you don't know.

All addresses take the usual Subsonic parameters (`u`, `c`, and `p` or `t` and `s`). Use `f=json`, which decides how errors look: like those of any other endpoint, with status 200 and `{"subsonic-response": {"status": "failed", "error": …}}`.

| address                               | answer                                                      |
| ------------------------------------- | ----------------------------------------------------------- |
| `/rest/getLibrary`                    | the whole library                                           |
| `/rest/getLibraryChanges?since=<rev>` | what changed after a revision, for clients without a socket |
| `/rest/librarySocket`                 | a websocket                                                 |
| `/rest/getPieceMovements?id=<wo-…>`   | the movements of a classical piece                          |
| `/rest/getPieceDescription?id=<wo-…>` | what Wikipedia says about a classical piece                 |
| `/rest/getPieceIncipits?id=<wo-…>`    | the opening bars of a classical piece and its movements     |

## the file

`getLibrary` answers with JSON, gzipped if the client accepts that:

```json
{
  "version": 1,
  "revision": "HYW25Z7EIYU6KNXOWCMFI4JTJE.1.93726",
  "musicFolders": ["Music"],
  "tables": {
    "songs": { "id": ["tr-1", "tr-2"], "title": ["One", "Two"], "track": [1, null] }
  }
}
```

Every table has an array for each column, and all of them are equally long. Row 1 above is `{id: "tr-2", title: "Two", track: null}`. All tables and columns are there, even if empty. Times are unix milliseconds, durations are seconds.

The file can be a little out of date. Its `revision` says what it has, and the changes since then make up for the rest.

### albums

All folders with songs in them.

| column             | type                 |                                                                                             |
| ------------------ | -------------------- | ------------------------------------------------------------------------------------------- |
| `id`               | string               |                                                                                             |
| `name`             | string               |                                                                                             |
| `nameLatin`        | string or null       | `name` in Latin letters, if that is different. for searching                                |
| `artists`          | artist ref[]         | can be empty, `getAlbumList2` leaves these albums out                                       |
| `created`          | time                 |                                                                                             |
| `year`             | number or null       |                                                                                             |
| `genres`           | string[]             | with everything they are a part of after them: "Free Jazz", "Avant-Garde Jazz", "Jazz". first those an admin picked |
| `lastFmGenres`     | string[] or null     | `getAlbum` has these first, then those of `genres` that aren't among them, ignoring case. null if an admin picked genres |
| `songCount`        | number               |                                                                                             |
| `duration`         | number               |                                                                                             |
| `coverArt`         | string or null       | for `getCoverArt`                                                                           |
| `animatedCoverArt` | string or null       | for `getAnimatedCoverArt`                                                                   |
| `releaseTypes`     | string[]             |                                                                                             |
| `recordLabels`     | string[]             |                                                                                             |
| `discTitles`       | [number, string][]   | disc and title                                                                              |
| `version`          | string or null       |                                                                                             |
| `path`             | string               | folder in the music folder                                                                  |
| `musicFolder`      | number               | index in `musicFolders`, and `musicFolderId` in Subsonic. -1 if it isn't configured anymore |

An artist ref is the ID of an artist, `"ar-5"`. If they are credited by another name, it is that ID and the name to show: `["ar-5", "Another Name"]`.

### artists

Everyone who is credited for an album or a song. `getArtists` only has those with an `albumCount`.

| column          | type           |                                                                      |
| --------------- | -------------- | -------------------------------------------------------------------- |
| `id`            | string         |                                                                      |
| `name`          | string         |                                                                      |
| `nameLatin`     | string or null |                                                                      |
| `sortName`      | string or null |                                                                      |
| `sortNameLatin` | string or null |                                                                      |
| `albumCount`    | number         | albums with them as an album artist                                  |
| `roles`         | string[]       | `albumartist`, `artist`, and those of `contributors`                 |
| `coverArt`      | string or null |                                                                      |

`getArtist` lists the albums that have the artist in their `artists`, or in `artists` or `contributors` of a song.

### songs

| column                                             | type                   |                                                                       |
| -------------------------------------------------- | ---------------------- | --------------------------------------------------------------------- |
| `id`                                               | string                 |                                                                       |
| `albumId`                                          | string                 |                                                                       |
| `title`                                            | string                 |                                                                       |
| `titleLatin`                                       | string or null         |                                                                       |
| `artists`                                          | artist ref[]           | if empty, show the first one of the album                             |
| `contributors`                                     | [string, artist ref][] | role (`composer`, `producer`, …) and artist                           |
| `track`, `discNumber`, `year`                      | number or null         |                                                                       |
| `genres`                                           | string[]               | like those of albums                                                  |
| `duration`                                         | number                 |                                                                       |
| `bitRate`                                          | number                 | kbit/s                                                                |
| `size`                                             | number                 | bytes                                                                 |
| `contentType`                                      | string                 |                                                                       |
| `filename`                                         | string                 | its path is the `path` of the album, `/`, and this                    |
| `created`                                          | time                   |                                                                       |
| `ownCoverArt`                                      | boolean                | its cover is its own `id` if true, otherwise the `coverArt` of the album |
| `trackGain`, `trackPeak`, `albumGain`, `albumPeak` | number or null         | all null if there is no ReplayGain                                    |

### genres

`id` (string, only used here), `name` (string), `albumCount` and `songCount` (number).

### relations

Songs that sample, cover or remix each other, if both are in the library. A row reads like a sentence, `from` `type` `to`: `tr-1` `samples` `tr-2`.

| column | type   |                                                                    |
| ------ | ------ | ------------------------------------------------------------------ |
| `id`   | string | only used here                                                     |
| `from` | string | song that is made from the other one. it samples, or covers, or …  |
| `type` | string |                                                                    |
| `to`   | string | song that was there before. it is sampled, or covered, or …        |

| `type`                                                                                       | `from` …                                               |
| -------------------------------------------------------------------------------------------- | ------------------------------------------------------ |
| `samples`                                                                                    | uses a piece of the recording `to`                     |
| `interpolates`                                                                               | plays or sings a part of `to` anew                     |
| `cover_of`                                                                                   | is a cover of `to`                                     |
| `mashes_up`                                                                                  | is a mashup of `to` and others, with a row for each    |
| `remix_of`, `edit_of`, `live_version_of`, `instrumental_of`, `acapella_of`, `karaoke_of`     | is this version of `to`                                |
| `based_on`                                                                                   | is based on `to` in another way, like with new lyrics  |

Each relation is there once. So for everything about a song, look for it in `from` and in `to`. If the library has a song several times, there can be a row for each of them.

The table is empty until an admin presses "add song relations". From then on it fills up over days, with new rows every ten minutes at most.

### composers

Composers of classical music. Everyone in here is one, whatever else they do, and nobody else is: an artist is a classical composer if their ID is in `artists` of a row.

| column                  | type           |                                                                                      |
| ----------------------- | -------------- | ------------------------------------------------------------------------------------ |
| `id`                    | string         | `co-1`, only used here                                                               |
| `name`                  | string         |                                                                                      |
| `sortName`              | string or null | "Chopin, Fryderyk"                                                                   |
| `artists`               | string[]       | IDs of artists. several if tags spell the name differently, none if only MusicBrainz credits them |
| `born`, `died`          | string or null | "1810-02-22", "1810-02" or "1810"                                                    |
| `firstYear`, `lastYear` | number or null | when they composed, as far as the years of their works are known                     |
| `periods`               | string[]       | as Wikidata calls them: "Romantic music"                                             |

Composers come first, and their pieces up to hours later if MusicBrainz is busy.

### pieces

What these composers wrote, also what the library has no recording of. Around 1,000 rows for Bach or Mozart, and far fewer for most others.

| column                   | type               |                                                                                       |
| ------------------------ | ------------------ | ------------------------------------------------------------------------------------- |
| `id`                     | string             | `wo-118`                                                                              |
| `composerId`             | string             |                                                                                       |
| `inLibrary`              | boolean            | whether a song performs it, or a part or another version of it                        |
| `listed`                 | boolean            | whether it belongs on a list of everything the composer wrote. not if it is lost, doubtful or a fragment, and not if it is another version. those are only here because a song performs them, or for the pieces in them |
| `name`                   | string             | "Nocturne no. 2 in E‐flat major, op. 9 no. 2: Andante"                                |
| `nameEnglish`            | string or null     | if `name` is in another language and there is one                                     |
| `note`                   | string or null     | what sets it apart from others of the same name                                       |
| `isCollection`           | boolean            | a collection of pieces, like "Nocturnes, op. 9"                                       |
| `parentId`               | string or null     | the collection it is in                                                               |
| `position`               | number or null     | where in there                                                                        |
| `set`, `number`          | string, number or null | numbered sets across the whole work: "Nocturne" and 2, "Symphony" and 9           |
| `key`                    | string or null     | "E-flat major"                                                                        |
| `nickname`               | string or null     | "Raindrop"                                                                            |
| `opus`                   | string or null     | "op. 9 no. 2"                                                                         |
| `catalogue`              | string or null     | its number in the catalogue that is used most for this composer: "BWV 988", "K. 626"  |
| `numbers`                | [string, string][] | all catalogues and the numbers in there                                               |
| `form`                   | string or null     | "nocturne"                                                                            |
| `type`                   | string or null     | as MusicBrainz calls it, which is broader: "Song"                                     |
| `scoring`                | string[]           | "piano", "string quartet"                                                             |
| `firstYear`, `lastYear`  | number or null     | when it was written                                                                   |
| `published`, `premiered` | number or null     | years                                                                                 |
| `status`                 | string[]           | "fragment", "sketch", "lost", "doubtful" or "spurious"                                |
| `version`, `versionOf`   | string or null     | only if it isn't `listed`: "arrangement", "version" or "adaptation", and the ID of the original if that is known |
| `arrangers`, `coComposers` | string[]         | names                                                                                 |
| `sources`                | object             | where values are from: `{"key": "musicbrainz", "scoring": "wikidata", "year": "parts"}` |

`sources` can have `key`, `form`, `scoring`, `year`, `opus`, `number` and `nickname`. A source is `musicbrainz`, `wikidata`, `alias` (another title on MusicBrainz), `title`, `position` (in its opus), `parts` (years of its parts) or `collection` (the year of the whole opus).

A collection is a row of its own, next to the pieces in it. To count pieces, leave collections out. Movements aren't here, see `getPieceMovements`.

### performances

Songs that perform one of these pieces, and who plays. Songs without a row aren't classical music, or nobody knows what they are.

| column                       | type           |                                                                                 |
| ---------------------------- | -------------- | ------------------------------------------------------------------------------- |
| `id`                         | string         | of the song                                                                     |
| `pieces`                     | object[]       | mostly one, in the order of the work. a song can have several movements          |
| `performers`                 | object[]       | soloists first, then ensembles and conductors. empty if they aren't known       |
| `recordedFrom`, `recordedTo` | string or null | "1975-09-27" or less exact                                                      |
| `recordedAt`                 | string or null | "Berliner Philharmonie"                                                         |

```json
{
  "id": "tr-50927",
  "pieces": [{
    "piece": "wo-5119", "movement": "wo-5143",
    "numeral": null, "title": "b. Tuba mirum", "place": [3, 2], "within": ["III. Sequenz"],
    "version": "version",
    "performed": {"name": "Requiem in D minor, K. 626: III. Sequenz: b. Tuba mirum", "note": "Süßmayr Edition", "arrangers": ["Franz Xaver Süßmayr"]}
  }],
  "performers": [
    {"role": "voice", "artist": null, "name": "José van Dam", "plays": ["bass"], "solo": false},
    {"role": "orchestra", "artist": "ar-214", "name": "Berliner Philharmoniker", "plays": [], "solo": false}
  ],
  "recordedFrom": "1975-09-27", "recordedTo": "1975-09-28", "recordedAt": "Berliner Philharmonie"
}
```

- `piece` has a row in `pieces`. It is a collection if all of it is one song.
- `movement`, `numeral` and `title` are null if the song is the whole piece. `place` are the positions of the movement and of the parts it is in, for sorting, and `within` the titles of these parts. `place` has a 0 if a position isn't known.
- `version` is null for the original. Otherwise the song performs an `arrangement`, a `version` (by the composer, or completed or edited by someone else) or an `adaptation` (new music from it). Then `performed` is the work that it really is. Its `note` and `arrangers` are those of the whole version if the movement has none. The movement is the one of that version, which may not be in `getPieceMovements`.
- `role` is `voice`, `instrument`, `choir`, `chorusmaster`, `ensemble`, `orchestra`, `concertmaster`, `conductor` or `performer`. `artist` is their ID if they are in `artists`. `plays` has instruments or the voice.

### userAlbums, userArtists, userSongs

What belongs to the user. Rows are only there for what is starred or rated, or was played. A starred album whose folder has no songs anymore has a row here, but none in `albums`. Keep the row, but don't show it. If the album comes back, its row here isn't sent again.

| column         | type         |                                                                                 |
| -------------- | ------------ | ------------------------------------------------------------------------------- |
| `id`           | string       | of the album, artist or song                                                    |
| `starred`      | time or null |                                                                                 |
| `rating`       | number       | 1 to 5, or 0                                                                    |
| `playCount`    | number       | only `userSongs`. can be a fraction, Subsonic rounds up                         |
| `playDuration` | number       | only `userSongs`. how long it was played, which is what `frequent` lists sort by |
| `played`       | time or null | only `userSongs`                                                                |

For an album, add up its songs: `Math.ceil(sum - 0.001)` for the play count, as fractions don't add up exactly, and the latest `played`.

## classical pieces

These are for one piece at a time, where the library would get too big. Servers that have them also have a table `pieces` in `getLibrary`.

`getPieceMovements?id=wo-229` answers with a table like those of `getLibrary`. It is empty if the piece has no movements. Movements are in their order, with each part before what is in it. If `position` is null, MusicBrainz doesn't say that it is a part of the piece, but its title does. It can be there twice then.

```json
{"tables": {"movements": {
  "id": ["wo-230", "wo-231"], "parentId": ["wo-229", "wo-229"], "position": [1, 2], "numeral": ["I", "II"],
  "title": ["Grave – Doppio movimento", "Scherzo"], "note": [null, null], "key": [null, null], "nickname": [null, null],
  "form": [null, "scherzo"], "scoring": [[], []]
}}}
```

`getPieceDescription?id=wo-118` has the introduction of an article. It can take some seconds the first time, then it is stored for 30 days.

```json
{
  "status": "ok",
  "text": "The Nocturnes, Op. 9 are a set of three nocturnes for solo piano written by Frédéric Chopin …",
  "title": "Nocturnes, Op. 9 (Chopin)", "url": "https://en.wikipedia.org/wiki/Nocturnes%2C_Op._9_(Chopin)",
  "source": "wikipedia", "license": "CC BY-SA 4.0",
  "about": "Nocturnes, op. 9"
}
```

`about` is what the article is about, which can be the collection that the piece is in. Without `text` there is no article. If `status` is `working` or `failed`, ask again after `retryAfter` seconds.

`getPieceIncipits?id=wo-118` has the opening bars, for [Verovio](https://www.verovio.org) to draw. First those of the piece, then those of its movements, in the order of `getPieceMovements`. Often only the movements have some, or only the piece.

```json
{"incipits": [
  {"id": "wo-118", "status": "ok", "format": "pae", "voice": "pf",
   "notation": "@clef:G-2\n@keysig:bBEA\n@timesig:12/8\n@data:'8B/''4.G+8{GFG}4.F4E'8B/''4G8C'''4C''8G4.B4A8G/4.F4G8D4.E4.C/",
   "source": "RISM", "url": "https://rism.online/sources/1001126731", "license": "CC BY 3.0"}
]}
```

- `status` is `ok`, `none` if there are no opening bars, or `unknown` if nobody looked for them yet. Only `ok` has the rest. They come from the database, so this is quick.
- `format` is `pae` (Plaine & Easie, about 100 characters) or `mei` (some kilobytes).
- `voice` is only there if it isn't the whole score: "vl 1", "S", "pf".
- `isOther` is true if they are those of another version of the piece, which can be in another key.
- Show `source`, `url` and `license` next to them. Most licenses ask for that, and some don't allow commercial use.

## revisions

A revision stands for everything up to some moment. It is a string that means nothing to a client, not even its order. Store the last one you got together with the data, and send it as `since`. It is only good for that data: keep a copy for each server and user.

If the server can't tell what changed since a revision, it answers with `{"type": "reset"}`. Load the file again then, and replace everything. This happens when

- too much changed (10,000 rows), so that loading the file is quicker,
- the database was replaced or restored from a backup,
- the revision is one of another user,
- the music folders were configured differently, or an update of the server changed what rows look like.

## changes

```json
{
  "type": "changes",
  "revision": "HYW25Z7EIYU6KNXOWCMFI4JTJE.1.93730",
  "more": false,
  "tables": { "userSongs": { "id": ["tr-1139"], "starred": [1798111025325], "rating": [0], "playCount": [1], "playDuration": [209], "played": [1798111025334] } },
  "removed": { "songs": ["tr-5"], "userSongs": ["tr-5"] }
}
```

`tables` looks like that of the file, but only has tables with changes. Rows are always complete. Replace the row with that ID, or add it. `removed` has the IDs that are gone from a table, which may be ones the client never had. Apply all of it, then store the revision.

There are up to 1,000 rows in one answer. If `more` is true, there is probably more right after it. The last one can be empty.

A song can come before its album, and similar, even if `more` is false. That happens during a scan. Keep the song, the album follows.

Getting the same change twice, or one that the file had already, does no harm.

## the socket

Connect to `ws://…/rest/librarySocket?…`. If that fails, a browser doesn't say why. Call `ping` to find out if the password is wrong. If the password is changed later, the socket closes with code 1008.

Messages are JSON, one per frame.

### from the client

`{"type": "subscribe", "since": "<rev>"}` starts the flow of changes. The answer is `changes`, even if there are none, or `reset`. More `changes` follow whenever something happens, usually within a second, or five during a scan. After a `reset` there are no more `changes` until the client subscribes again, with the revision of the new file. Everything else goes on as usual. Apart from that, subscribe once per connection. To load the file again for another reason, connect again too, as changes that are older than the new file could still be on their way.

What the user does:

```json
{"type": "star",       "id": "4e8a…", "item": "al-7",  "time": 1798111025325}
{"type": "unstar",     "id": "5f01…", "item": "ar-3"}
{"type": "rate",       "id": "9c2b…", "item": "tr-12", "rating": 4}
{"type": "play",       "id": "c77d…", "item": "tr-12", "time": 1798111025325}
{"type": "nowPlaying", "id": "d410…", "item": "tr-12"}
```

- `id` is unique to the message, for example a UUID. A message with an ID that was used before is confirmed but does nothing. So keep messages until there is an answer, and send them again after connecting. IDs are remembered for 90 days.
- Send them in order, and wait for the answer to one before sending the next. Otherwise a star that failed for a moment could be sent again after the unstar that followed it.
- `item` is an album, artist or song. `play` and `nowPlaying` only take songs.
- `time` is when it happened. `play` needs one, and `nowPlaying` should have it if it was not just now. It means the start of the song, like that of `scrobble`.
- `rating` is 1 to 5, or 0 to remove it.

`play` counts as a play, and is passed on to Last.fm and ListenBrainz, if the user has linked them and the song has a title tag. `nowPlaying` only sets `played`, and is passed on if the song can't have ended yet. The client doesn't have to wait for either service, they are told in the background, and again if they are down, for up to 14 days.

### from the server

- `{"type": "changes", …}` and `{"type": "reset"}`, see above. What the client's own actions change comes back as `changes` too, before or after the `done`. They only have the result: a star that is removed right away may not show up at all. So go by `done`, not by `changes`, to know that a message arrived.
- `{"type": "done", "id": "4e8a…"}`: the message is stored on the server. Last.fm and ListenBrainz may not know yet.
- `{"type": "failed", "id": "4e8a…", "code": "notFound", "message": "al-7: not found", "retry": false}`: it isn't. `code` is `invalid` (makes no sense, or a type the server doesn't know), `notFound` (the item is gone) or `error` (a problem of the server). Forget the message unless `retry` is true. `id` is empty if the message didn't have one.
- `{"type": "alive"}` every 25 seconds. If nothing at all came for a minute, the connection is dead. Close it and connect again.

The server closes connections that don't take a message, or don't answer a ping, within 20 seconds.
