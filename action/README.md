# Dockerbuild Report Action

This GitHub Action generates a Markdown or HTML report from a `.dockerbuild` file and outputs it to a file and the GitHub Actions summary.

## Usage with Two Jobs and Artifacts

If the `.dockerbuild` file is uploaded as an artifact in a previous job (e.g., by a post step), use a two-job workflow:

```yaml
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Build Docker image
        uses: docker/build-push-action@v5
        with:
          outputs: type=dockerbuild,dest=build.dockerbuild
      - name: Upload dockerbuild artifact
        uses: actions/upload-artifact@v4
        with:
          name: dockerbuild
          path: build.dockerbuild

  report:
    needs: build
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Download dockerbuild artifact
        uses: actions/download-artifact@v4
        with:
          name: dockerbuild
      - name: Generate report (Markdown summary)
        uses: itxaka/dockerbuild-report-action@v1
        with:
          dockerbuild_file: build.dockerbuild
          output_file: buildkit_report.md
          output_format: md
      - name: Generate report (HTML summary)
        uses: itxaka/dockerbuild-report-action@v1
        with:
          dockerbuild_file: build.dockerbuild
          output_file: buildkit_report.html
          output_format: html
```

The report will be available as an artifact and in the workflow summary (Markdown or HTML, as selected).
