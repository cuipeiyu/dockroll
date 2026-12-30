// Package bundle implements the client-side upload bundle used by
// `dockroll nginx add` and `dockroll deploy add`: original files are staged in
// a private per-UID temp directory, then packed into a deterministic gzip tar
// archive whose sha1 digest is the bundle id ("sha1:<40 hex>").
//
// Development notes:
//   - The archive MUST stay byte-for-byte deterministic: files are ordered by
//     path (meta.Files), tar headers carry no timestamps, and the gzip header
//     has a zero ModTime. Any change to WriteArchive that adds timestamps,
//     random ordering or extra headers breaks content-addressable dedup.
//   - The digest algorithm is encoded in the id prefix. The receiver picks the
//     algorithm from the prefix (DigestScheme / VerifyArchiveDigest); adding a
//     new algorithm means extending both the prefix validation and the
//     server-side verifier (internal/nginxconf VerifyUpload).
//   - Legacy random ids (timestamp + random suffix, no colon) stay valid so
//     existing metadata and upload directories keep working.
//   - A bundle never carries a service-name override: the deploy derives the
//     primary service and image from the compose file on the daemon side.
package bundle
