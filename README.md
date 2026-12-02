# PhoneSync

Sync a Windows 7 folder with a phone, using Firebase Firestore (free Spark plan).

## Firestore rules (replace EMAIL with your user email)

    rules_version = '2';
    service cloud.firestore {
      match /databases/{database}/documents {
        match /{document=**} {
          allow read, write: if request.auth != null
            && request.auth.token.email == "EMAIL";
        }
      }
    }

## Data format (the phone app must use the same)

Collection `files`, one document per file:

| field    | type    | meaning                                  |
|----------|---------|------------------------------------------|
| path     | string  | relative path, with "/" (example: a/b.xlsx) |
| hash     | string  | SHA-256 of the original file, hex        |
| size     | integer | original size in bytes                   |
| modified | integer | file modified time, unix milliseconds    |
| updated  | integer | last change time, unix milliseconds      |
| chunks   | integer | number of chunk documents                |
| deleted  | boolean | true = file was deleted (keep the doc)   |
| source   | string  | "pc" or "phone"                          |

Sub-collection `files/{id}/chunks/{00000, 00001, ...}`:
field `data` (bytes) = part of the GZIP-compressed file, max 600 KB each.

Document id: SHA-1 hex of the path (the PC also accepts any id).

## Folders and files on the PC

- `config.json`, `state.json`, `sync.log` are next to the EXE.
- Deleted files are moved to `.deleted` inside the sync folder.
- If both sides changed a file, the newer one wins and the older is kept as "name (conflict ...)".
