#!/usr/bin/env python3
from __future__ import annotations

import html.parser
import fnmatch
import pathlib
import re
import sys
import urllib.parse

import changelog

ROOT = pathlib.Path(__file__).resolve().parents[1]
SITE = ROOT / "site"

WEBSITE_ROUTES = [
    "/",
    "/guide/",
]

WEBSITE_FILES = [
    "index.md",
    "guide.md",
    "llms.txt",
    "favicon.svg",
    "styles/site.css",
    "scripts/site.js",
]

DOCS_ROUTES = [
    "/docs/",
    "/docs/api-server/",
    "/docs/architecture/overview/",
    "/docs/architecture/postgresql/",
    "/docs/architecture/search-ranking/",
    "/docs/architecture/storage/",
    "/docs/changelog/",
    "/docs/cli-reference/",
    "/docs/configuration/",
    "/docs/development/",
    "/docs/faq/",
    "/docs/guides/oauth-setup/",
    "/docs/guides/remote-deployment/",
    "/docs/guides/verification/",
    "/docs/introduction/",
    "/docs/setup/",
    "/docs/troubleshooting/",
    "/docs/usage/analytics/",
    "/docs/usage/chat/",
    "/docs/usage/deduplication/",
    "/docs/usage/deletion/",
    "/docs/usage/exporting/",
    "/docs/usage/importing/",
    "/docs/usage/multi-account/",
    "/docs/usage/querying/",
    "/docs/usage/searching/",
    "/docs/usage/text-messages/",
    "/docs/usage/tui/",
    "/docs/usage/vector-search/",
    "/docs/web-ui/",
]

REQUIRED_SITEMAP_URLS = [
    "https://msgvault.io/",
    "https://msgvault.io/docs/",
    "https://msgvault.io/docs/api-server/",
    "https://msgvault.io/docs/architecture/overview/",
    "https://msgvault.io/docs/architecture/postgresql/",
    "https://msgvault.io/docs/architecture/search-ranking/",
    "https://msgvault.io/docs/architecture/storage/",
    "https://msgvault.io/docs/changelog/",
    "https://msgvault.io/docs/cli-reference/",
    "https://msgvault.io/docs/configuration/",
    "https://msgvault.io/docs/development/",
    "https://msgvault.io/docs/faq/",
    "https://msgvault.io/docs/guides/oauth-setup/",
    "https://msgvault.io/docs/guides/remote-deployment/",
    "https://msgvault.io/docs/guides/verification/",
    "https://msgvault.io/docs/introduction/",
    "https://msgvault.io/docs/setup/",
    "https://msgvault.io/docs/troubleshooting/",
    "https://msgvault.io/docs/usage/analytics/",
    "https://msgvault.io/docs/usage/chat/",
    "https://msgvault.io/docs/usage/deduplication/",
    "https://msgvault.io/docs/usage/deletion/",
    "https://msgvault.io/docs/usage/exporting/",
    "https://msgvault.io/docs/usage/importing/",
    "https://msgvault.io/docs/usage/multi-account/",
    "https://msgvault.io/docs/usage/querying/",
    "https://msgvault.io/docs/usage/searching/",
    "https://msgvault.io/docs/usage/text-messages/",
    "https://msgvault.io/docs/usage/tui/",
    "https://msgvault.io/docs/usage/vector-search/",
    "https://msgvault.io/docs/web-ui/",
]

WIDE_IMAGE = "https://msgvault.io/docs/assets/static/og-image.png"
REQUIRED_OG_IMAGES = [
    ("og:image", WIDE_IMAGE),
    ("og:image:width", "1200"),
    ("og:image:height", "630"),
    ("og:image", "https://msgvault.io/docs/assets/static/og-image-square.png"),
    ("og:image:width", "1200"),
    ("og:image:height", "1200"),
]

REQUIRED_METADATA = [
    '<meta property="og:type" content="website">',
    '<meta property="og:site_name" content="msgvault">',
]

STATIC_ASSETS = [
    "favicon-192.png",
    "favicon-512.png",
    "favicon.svg",
    "how-it-works.svg",
    "oauth-multi-account.svg",
    "og-image.png",
    "og-image.svg",
    "og-image-square.png",
    "og-image-square.svg",
]

GENERATED_ASSETS = [
    "concepts/account-collection-concept.png",
    "concepts/deduplication-concept.png",
    "concepts/oauth-multi-account-concept.png",
    "concepts/safety-ladder-concept.png",
    "concepts/survivor-selection-concept.png",
    "list-senders.svg",
    "stats.svg",
    "tui-all-messages.svg",
    "tui-deletion.svg",
    "tui-domains.svg",
    "tui-drilldown.svg",
    "tui-filter-modal.svg",
    "tui-labels.svg",
    "tui-message-detail.svg",
    "tui-search-drilldown.svg",
    "tui-search-sender.svg",
    "tui-search-subject.svg",
    "tui-selection.svg",
    "tui-senders.svg",
    "tui-subgroup-recipients.svg",
    "tui-subgroup-time.svg",
    "tui-thread.svg",
    "tui-time-daily.svg",
    "tui-time-monthly.svg",
    "tui-time-yearly.svg",
    "tui-time.svg",
]

FORBIDDEN_PATTERNS = [
    "virtual:starlight",
    "@astrojs/starlight",
    "<Tabs",
    "<TabItem",
    "<Card",
    "<CardGrid",
    "<Screenshot",
    "<Aside",
    ":::",
    "set:html",
    "sl-markdown-content",
]

# Local credential/secret artifacts that must never appear in the published site.
# Keep in sync with credential_globs in docs/zensical-docs.sh. Patterns are matched
# against the lowercased file name, so they must be written lowercase.
FORBIDDEN_SITE_FILENAMES = [
    "client_secret*.json",
    "oauth_client*.json",
    "credentials*.json",
    "service_account*.json",
    "service-account*.json",
    "token.json",
    "tokens.json",
    "token-*.json",
    "*.pem",
    "*.key",
    "*.crt",
    "*.cer",
    "*.der",
    "*.p12",
    "*.pfx",
    "*.p8",
    "*.jks",
    "*.keystore",
    "*.ppk",
    "id_rsa*",
    "id_dsa*",
    "id_ecdsa*",
    "id_ed25519*",
    "*.tfstate",
    "*.tfstate.backup",
    "*.tfvars",
]

ALLOWED_MISSING_LOCAL_PATHS = {
    "/install.sh",
    "/install.ps1",
}

FETCHED_LINK_RELS = {
    "apple-touch-icon",
    "apple-touch-startup-image",
    "icon",
    "manifest",
    "mask-icon",
    "modulepreload",
    "prefetch",
    "preload",
    "prerender",
    "stylesheet",
}

CSS_URL_RE = re.compile(
    r"url\(\s*(?:\"([^\"]*)\"|'([^']*)'|([^)]*?))\s*\)", re.IGNORECASE
)


def fail(message: str) -> None:
    print(f"FAIL: {message}", file=sys.stderr)
    raise SystemExit(1)


def route_to_file(route: str) -> pathlib.Path:
    if route == "/":
        return SITE / "index.html"
    return SITE / route.strip("/") / "index.html"


def is_local_file_path(path: str) -> bool:
    return pathlib.PurePosixPath(path).suffix != ""


def rel_tokens(value: str) -> set[str]:
    return {token.lower() for token in value.split()}


def is_fetched_link_resource(attrs: dict[str, str]) -> bool:
    return bool(rel_tokens(attrs.get("rel", "")) & FETCHED_LINK_RELS)


def srcset_urls(value: str) -> list[str]:
    urls: list[str] = []
    index = 0
    while index < len(value):
        while index < len(value) and value[index] in " \t\r\n,":
            index += 1
        if index >= len(value):
            break

        start = index
        while index < len(value) and not value[index].isspace() and value[index] != ",":
            index += 1
        url = value[start:index]
        if url:
            urls.append(url)

        while index < len(value) and value[index] != ",":
            index += 1
        if index < len(value):
            index += 1

    return urls


class LinkParser(html.parser.HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self.meta: list[dict[str, str]] = []
        self.ids: set[str] = set()
        self.links: list[str] = []
        self.markdown_links: list[str] = []
        self.nav_links: list[str] = []
        self.assets: list[str] = []
        self.style_attrs: list[str] = []
        self.style_blocks: list[str] = []
        self.fragment_nav_labels: list[tuple[str, str]] = []
        self._in_style = False
        self._nav_label_href: str | None = None
        self._nav_label_text: list[str] = []
        self._nav_label_depth = 0

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        attr = {key: value or "" for key, value in attrs}
        if tag == "meta":
            self.meta.append(attr)
        if self._nav_label_href is not None:
            self._nav_label_depth += 1
        if "id" in attr:
            self.ids.add(attr["id"])
        if tag == "a" and "href" in attr:
            self.links.append(attr["href"])
            classes = set(attr.get("class", "").split())
            if "md-nav__link" in classes:
                self.nav_links.append(attr["href"])
            if "md-nav__link" in classes and attr["href"].startswith("#"):
                self._nav_label_href = attr["href"]
                self._nav_label_text = []
                self._nav_label_depth = 1
        if (
            tag == "link"
            and "alternate" in rel_tokens(attr.get("rel", ""))
            and attr.get("type") == "text/markdown"
        ):
            self.markdown_links.append(attr.get("href", ""))
        if tag in {"img", "script", "source"} and "src" in attr:
            self.assets.append(attr["src"])
        if tag in {"img", "source"} and "srcset" in attr:
            self.assets.extend(srcset_urls(attr["srcset"]))
        if tag == "video" and "poster" in attr:
            self.assets.append(attr["poster"])
        if tag == "link" and "href" in attr and is_fetched_link_resource(attr):
            self.assets.append(attr["href"])
        if "style" in attr:
            self.style_attrs.append(attr["style"])
        if tag == "style":
            self._in_style = True

    def handle_data(self, data: str) -> None:
        if self._in_style:
            self.style_blocks.append(data)
        if self._nav_label_href is not None:
            self._nav_label_text.append(data)

    def handle_endtag(self, tag: str) -> None:
        if tag == "style":
            self._in_style = False
        if self._nav_label_href is not None:
            self._nav_label_depth -= 1
            if self._nav_label_depth == 0:
                label = " ".join("".join(self._nav_label_text).split())
                self.fragment_nav_labels.append((self._nav_label_href, label))
                self._nav_label_href = None
                self._nav_label_text = []


def parse_html(path: pathlib.Path) -> LinkParser:
    parser = LinkParser()
    parser.feed(path.read_text(encoding="utf-8", errors="ignore"))
    return parser


def require_site_child(target: pathlib.Path, reference: str, current: pathlib.Path) -> pathlib.Path:
    resolved = target.resolve()
    site = SITE.resolve()
    if not resolved.is_relative_to(site):
        fail(f"local reference escapes site output: {reference} in {current}")
    return resolved


def target_file(current: pathlib.Path, href: str) -> pathlib.Path | None:
    parsed = urllib.parse.urlparse(href)
    if parsed.scheme or parsed.netloc or href.startswith("data:"):
        return None
    if parsed.path in ALLOWED_MISSING_LOCAL_PATHS:
        return None

    decoded_path = urllib.parse.unquote(parsed.path)
    if decoded_path.startswith("/"):
        if is_local_file_path(decoded_path):
            return require_site_child(SITE / decoded_path.lstrip("/"), href, current)
        route = decoded_path if decoded_path.endswith("/") else decoded_path + "/"
        return require_site_child(route_to_file(route), href, current)

    base = current.parent
    path = decoded_path or current.name
    resolved = (base / path).resolve()
    require_site_child(resolved, href, current)
    if resolved.is_dir():
        return require_site_child(resolved / "index.html", href, current)
    if resolved.suffix:
        return resolved
    return require_site_child(resolved / "index.html", href, current)


def check_local_asset(current: pathlib.Path, asset: str) -> pathlib.Path | None:
    parsed = urllib.parse.urlparse(asset)
    if parsed.scheme or parsed.netloc or asset.startswith("data:"):
        return None
    decoded_path = urllib.parse.unquote(parsed.path)
    if not decoded_path:
        return None
    if decoded_path.startswith("/"):
        target = SITE / decoded_path.lstrip("/")
    else:
        target = current.parent / decoded_path
    target = require_site_child(target, asset, current)
    if not target.is_file():
        fail(f"missing asset {asset} referenced by {current}")
    return target


def css_url_refs(text: str) -> list[str]:
    refs: list[str] = []
    for match in CSS_URL_RE.finditer(text):
        ref = next((group for group in match.groups() if group is not None), "")
        ref = ref.strip()
        if ref:
            refs.append(ref)
    return refs


def fragment_id(fragment: str) -> str:
    return urllib.parse.unquote(fragment)


def check_expected_asset_files() -> None:
    for asset in STATIC_ASSETS:
        path = SITE / "docs" / "assets" / "static" / asset
        if not path.is_file():
            fail(f"missing built static asset {path.relative_to(SITE)}")
    for asset in GENERATED_ASSETS:
        path = SITE / "docs" / "assets" / "generated" / asset
        if not path.is_file():
            fail(f"missing built generated asset {path.relative_to(SITE)}")
        if path.suffix == ".svg":
            text = path.read_text(encoding="utf-8", errors="ignore")
            if "font-family=" in text and "monospace" not in text:
                fail(
                    "generated terminal SVG lacks monospace fallback: "
                    f"{path.relative_to(SITE)}"
                )


def check_fragment_nav_labels(current: pathlib.Path, parser: LinkParser) -> None:
    for href, label in parser.fragment_nav_labels:
        for token in label.split():
            if len(token) > 30:
                fail(
                    "fragment nav label has a long unbroken token that can overflow "
                    f"the sidebar: {label!r} ({href}) in {current}"
                )


def check_public_site_file_inventory(site: pathlib.Path = SITE) -> None:
    for path in site.rglob("*"):
        rel = path.relative_to(site)
        for part in rel.parts:
            if part.startswith("."):
                fail(f"forbidden public site dotfile: {rel.as_posix()}")

        name = path.name.lower()
        for pattern in FORBIDDEN_SITE_FILENAMES:
            if fnmatch.fnmatchcase(name, pattern):
                fail(f"forbidden public site credential file: {rel.as_posix()}")


def check_markdown_source(markdown_route: str, markdown_file: pathlib.Path) -> None:
    source = ROOT / markdown_route.removeprefix("/docs/")
    expected = (
        changelog.render().encode("utf-8")
        if markdown_route == "/docs/changelog.md"
        else source.read_bytes()
    )
    if markdown_file.read_bytes() != expected:
        fail(f"published Markdown differs from its source: {markdown_route}")


def main() -> None:
    if not SITE.exists():
        fail("site directory does not exist. Run the Zensical build first.")

    check_public_site_file_inventory()

    for route in WEBSITE_ROUTES + DOCS_ROUTES:
        path = route_to_file(route)
        if not path.exists():
            fail(f"missing route {route}: {path}")

    for relative in WEBSITE_FILES:
        if not (SITE / relative).is_file():
            fail(f"missing website file {relative}")
    if not any((SITE / "fonts").glob("*.woff2")):
        fail("missing website fonts")

    if not (SITE / "docs" / "404.html").exists():
        fail("missing docs/404.html")
    if not (SITE / "sitemap.xml").exists():
        fail("missing sitemap.xml at the site root")
    sitemap_text = (SITE / "sitemap.xml").read_text(encoding="utf-8", errors="ignore")
    for url in REQUIRED_SITEMAP_URLS:
        if f"<loc>{url}</loc>" not in sitemap_text:
            fail(f"missing sitemap URL {url}")

    check_expected_asset_files()

    html_files = list(SITE.rglob("*.html"))
    docs_index_text = (SITE / "docs" / "index.html").read_text(
        encoding="utf-8", errors="ignore"
    )
    if "msgvault-logo-text" in docs_index_text:
        fail("header logo must be icon-only; remove msgvault-logo-text")

    leaked_overrides = [path for path in html_files if "overrides" in path.relative_to(SITE).parts]
    if leaked_overrides:
        fail(
            "override templates leaked into site output: "
            + ", ".join(str(path.relative_to(SITE)) for path in leaked_overrides)
        )
    all_text = "\n".join(
        path.read_text(encoding="utf-8", errors="ignore") for path in html_files
    )
    for marker in REQUIRED_METADATA:
        if marker not in all_text:
            fail(f"missing required generated metadata: {marker}")
    for pattern in FORBIDDEN_PATTERNS:
        if pattern in all_text:
            fail(f"forbidden generated marker found: {pattern}")

    parsed_by_file = {path.resolve(): parse_html(path) for path in html_files}
    llms_text = (SITE / "llms.txt").read_text(encoding="utf-8")
    for current, parser in parsed_by_file.items():
        images = [
            (meta["property"], meta.get("content"))
            for meta in parser.meta
            if meta.get("property", "").startswith("og:image")
        ]
        if images != REQUIRED_OG_IMAGES:
            fail(f"expected wide then square Open Graph images with dimensions in {current}, got {images}")
        twitter = {meta.get("name"): meta.get("content") for meta in parser.meta}
        if (
            twitter.get("twitter:card") != "summary_large_image"
            or twitter.get("twitter:image") != WIDE_IMAGE
        ):
            fail(f"expected a large Twitter card with the wide image in {current}")
        if current.name != "index.html":
            continue
        route = "/" + current.relative_to(SITE.resolve()).as_posix().removesuffix("index.html")
        markdown_route = (
            route + "index.md" if route in {"/", "/docs/"} else route.rstrip("/") + ".md"
        )
        markdown_file = SITE / markdown_route.lstrip("/")
        if not markdown_file.is_file():
            fail(f"missing Markdown companion for {route}: {markdown_route}")
        markdown_url = "https://msgvault.io" + markdown_route
        if markdown_url not in parser.markdown_links:
            fail(f"missing Markdown alternate link on {route}: {markdown_url}")
        if f"]({markdown_url})" not in llms_text:
            fail(f"llms.txt is missing Markdown page {markdown_url}")
        if markdown_route.startswith("/docs/"):
            check_markdown_source(markdown_route, markdown_file)
    docs_index = SITE / "docs" / "index.html"
    index_parser = parsed_by_file[docs_index.resolve()]
    web_ui_route = route_to_file("/docs/web-ui/").resolve()
    if not any(
        (target_file(docs_index, href) or pathlib.Path()).resolve() == web_ui_route
        for href in index_parser.nav_links
    ):
        fail("Web UI is missing from the rendered primary navigation")
    for current, parser in parsed_by_file.items():
        for href in parser.links:
            parsed = urllib.parse.urlparse(href)
            if href.startswith("#"):
                fragment = fragment_id(parsed.fragment)
                if fragment and fragment not in parser.ids:
                    fail(f"missing local fragment {href} in {current}")
                continue
            target = target_file(current, href)
            if target is None:
                continue
            if target.suffix == ".html":
                if parsed.fragment:
                    target_parser = parsed_by_file.get(target.resolve())
                    if target_parser is None:
                        fail(f"missing linked page for fragment {href} in {current}")
                    if fragment_id(parsed.fragment) not in target_parser.ids:
                        fail(f"missing fragment {href} in {target}")
                elif not target.exists():
                    fail(f"missing internal page {href} in {current}")
            elif not target.exists():
                fail(f"missing linked file {href} in {current}")

        for asset in parser.assets:
            check_local_asset(current, asset)
        for css_text in parser.style_attrs + parser.style_blocks:
            for asset in css_url_refs(css_text):
                check_local_asset(current, asset)
        check_fragment_nav_labels(current, parser)

    print("built site checks passed")


if __name__ == "__main__":
    main()
