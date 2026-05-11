# Go Ethereum Classic — Fork Documentation

The full documentation is available at **[GitHub Pages](https://diega.github.io/go-ethereum-classic/)**.

## Available versions

- [v1.17.3](https://diega.github.io/go-ethereum-classic/1.17.3/)
- [v1.17.2](https://diega.github.io/go-ethereum-classic/1.17.2/)
- [v1.16.8](https://diega.github.io/go-ethereum-classic/1.16.8/)

## Development

To regenerate the documentation locally:

```bash
# Generate wiki format (flat markdown)
go run generate.go --repo-root=../go-ethereum --core-geth-root=../core-geth

# Generate mkdocs format (for GitHub Pages)
go run generate.go --repo-root=../go-ethereum --core-geth-root=../core-geth \
    --format=mkdocs --out-dir=/tmp/site

# Preview locally
mike serve -F /tmp/site/mkdocs.yml
```
