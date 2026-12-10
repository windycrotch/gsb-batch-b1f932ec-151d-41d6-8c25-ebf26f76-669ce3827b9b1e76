# Rizzbase Studio

Rizzbase Studio is the Wails desktop application for working with local
encrypted Projects. It uses the Go engine directly; it does not start a hosted
service or upload Project data.

## Project formats

- **Create:** choose V1 (single encrypted file, 64 MiB encoded limit) or V2
  preview (a directory of encrypted 64 KiB pages).
- **Open:** use **Open Project** to select a V1 `.rizz` file, or **Open V2
  Folder** to select a V2 `.rizz` directory.
- **Restore:** inspect a JSON backup before importing it, then choose V1 or V2
  for the new encrypted destination. Backups are plaintext and limited to 64
  MiB.
- **Migrate:** while a V1 Project is open, choose **Migrate Copy to V2** and
  select a new destination. Studio verifies and opens the V2 copy without
  replacing the V1 source. Close other apps writing to the source before
  migrating.

V2 is a preview, not a 4 GiB usability guarantee. Studio's full-project open
and edit operations still materialize the complete Project in memory. JSON
backup export also materializes the Project and has a 64 MiB limit. For
measured performance and remaining validation gates, see
[Project size scaling](#/docs/project-scaling).

## Privacy

Studio keeps the passphrase in application memory only while a Project is open.
Closing the Project or exiting Studio clears the stored passphrase. There is no
passphrase recovery. Exported JSON is unencrypted plaintext; store it securely
and remove it when it is no longer needed.

The browser version at the website's `/studio` route is only a sample-data
preview. It cannot access local files. Launch the Wails desktop application to
create, open, restore, or migrate real Projects.

## Development

See the [Studio development and packaging guide](https://github.com/pazti/Rizz-Base/blob/main/studio/README.md)
for prerequisites, local builds, and Windows Store packaging.
