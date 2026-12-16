# justdownload-hf 🔁

Hugging Face downloads that don't start over.

I got tired of model downloads from Hugging Face dying halfway and not picking
up properly where they stopped. The official downloader seems tuned for
datacenter links: lots of parallel connections, built for a pipe that never
blips. On a normal home connection, one small hiccup costs way more than it
should. 😩

justdownload-hf keeps every byte it already got, and it's built for the
network you actually have.

🚧 **Early days.** There's nothing to download with yet.

## 🛠️ Hacking on it

PRs are welcome! 🙌 Found a bug or have an idea? Open an issue or send a PR.
Before you send one, run the tests:

```sh
go test -race ./...
```

## 📄 License

Apache-2.0. See [LICENSE](LICENSE).
