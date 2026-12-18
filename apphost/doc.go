// Package apphost is the app host's process (ADR 0032, items 13 to 22):
// the executable a launcher such as the macOS app starts, which runs the
// agents of the bundles linked into it over one workspace and serves
// their pages on loopback. Its main is
//
//	func main() { apphost.Main(standalone.AppProgram{Name: "...", Version: "...", Bundles: ...}) }
//
// docs/contract.md, section 6, is its contract with a launcher: the
// arguments, the session token, the one ready line on stdout, /healthz,
// and how it stops.
//
// The workspace is one person's own folder, but the server faces others:
// pages of other sites open in that person's browser, and any process that
// can reach loopback. Every request passes one route table and its checks
// (server.go), and nothing but /healthz, the static files and the sign-in
// is answered without the token or a session.
//
// What the pages show, an agent wrote, perhaps from a document somebody
// sent: the templates escape all of it, and a file it made is only ever a
// download. Every answer to a request goes through process.answer,
// and every request to stop a run through process.cancelRun.
package apphost
