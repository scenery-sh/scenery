use std::collections::BTreeMap;

use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::Deserialize;

/// Declarative frontend Content-Security-Policy with separate production and
/// optional development override policies.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub(crate) struct FrontendCsp {
    pub prod: FrontendCspPolicy,
    #[serde(default)]
    pub dev: Option<FrontendCspPolicy>,
}

/// One resolved Content-Security-Policy (production or development).
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub(crate) struct FrontendCspPolicy {
    pub directives: BTreeMap<String, Vec<String>>,
    #[serde(default)]
    pub report_only: bool,
    #[serde(default)]
    pub nonce: bool,
}

impl FrontendCsp {
    /// Selects the active policy for the current runtime mode.
    pub(crate) fn policy(&self, development: bool) -> &FrontendCspPolicy {
        if development {
            self.dev.as_ref().unwrap_or(&self.prod)
        } else {
            &self.prod
        }
    }

    pub(crate) fn verify(&self) -> Result<()> {
        self.prod.verify()?;
        if let Some(dev) = &self.dev {
            dev.verify()?;
        }
        Ok(())
    }
}

impl FrontendCspPolicy {
    pub(crate) fn verify(&self) -> Result<()> {
        ensure!(
            !self.directives.is_empty(),
            "frontend CSP must declare at least one directive"
        );
        let mut has_placeholder = false;
        for (name, tokens) in &self.directives {
            ensure!(
                !name.is_empty()
                    && name
                        .bytes()
                        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-'),
                "invalid frontend CSP directive name: {name}"
            );
            for token in tokens {
                ensure!(
                    !token.is_empty() && !has_forbidden_csp_bytes(token.as_bytes()),
                    "invalid frontend CSP directive token in {name}"
                );
                if token.eq_ignore_ascii_case("'nonce'") {
                    has_placeholder = true;
                }
            }
        }
        ensure!(
            !has_placeholder || self.nonce,
            "frontend CSP uses 'nonce' placeholder without nonce enabled"
        );
        Ok(())
    }

    pub(crate) fn header_name(&self) -> &'static str {
        if self.report_only {
            "content-security-policy-report-only"
        } else {
            "content-security-policy"
        }
    }

    /// Returns true when a style directive explicitly declares the `'nonce'`
    /// placeholder so `<style>` elements should also receive the request nonce.
    pub(crate) fn needs_style_nonce(&self) -> bool {
        if !self.nonce {
            return false;
        }
        ["style-src", "style-src-elem"].iter().any(|name| {
            self.directives.get(*name).is_some_and(|tokens| {
                tokens
                    .iter()
                    .any(|token| token.eq_ignore_ascii_case("'nonce'"))
            })
        })
    }

    /// Serializes the policy into an HTTP header value, substituting or
    /// appending `'nonce-<value>'` when nonce injection is enabled.
    pub(crate) fn header_value(&self, nonce: Option<&str>) -> String {
        let mut directives = self.directives.clone();
        if self.nonce
            && let Some(nonce_val) = nonce
        {
            let nonce_token = format!("'nonce-{nonce_val}'");
            let mut replaced = false;
            for tokens in directives.values_mut() {
                for token in tokens.iter_mut() {
                    if token.eq_ignore_ascii_case("'nonce'") {
                        *token = nonce_token.clone();
                        replaced = true;
                    }
                }
            }
            if !replaced {
                if let Some(script_src) = directives.get_mut("script-src") {
                    script_src.push(nonce_token);
                } else {
                    let mut inherited: Vec<String> = directives
                        .get("default-src")
                        .into_iter()
                        .flatten()
                        .filter(|token| !token.eq_ignore_ascii_case("'none'"))
                        .cloned()
                        .collect();
                    inherited.push(nonce_token);
                    directives.insert("script-src".to_owned(), inherited);
                }
            }
        }
        directives
            .into_iter()
            .map(|(name, tokens)| {
                if tokens.is_empty() {
                    name
                } else {
                    format!("{name} {}", tokens.join(" "))
                }
            })
            .collect::<Vec<_>>()
            .join("; ")
    }
}

fn has_forbidden_csp_bytes(bytes: &[u8]) -> bool {
    bytes
        .iter()
        .any(|&b| b <= 0x20 || b == 0x7f || b == b';' || b == b',')
}

/// Generates a fresh per-request CSPRNG base64 nonce with 144 bits of entropy
/// (24 standard base64 characters without padding).
pub(crate) fn generate_nonce() -> Result<String> {
    let mut raw = [0u8; 18];
    getrandom::fill(&mut raw)
        .map_err(|err| anyhow::anyhow!("failed to generate CSP nonce: {err}"))?;
    Ok(STANDARD.encode(raw))
}

/// Injects `nonce="<nonce>"` into `<script ...>` opening tags (and `<style ...>`
/// tags when `inject_styles` is true) while preserving existing attributes,
/// avoiding duplicate `nonce` attributes, and ignoring HTML comments and
/// raw-text element bodies (`<script>`, `<style>`, `<textarea>`, `<title>`).
pub(crate) fn inject_html_nonce(html: &str, nonce: &str, inject_styles: bool) -> String {
    let bytes = html.as_bytes();
    let mut out = String::with_capacity(html.len() + 64);
    let mut last_copied = 0usize;
    let mut i = 0usize;

    while i < bytes.len() {
        let Some(rel) = bytes[i..].iter().position(|&b| b == b'<') else {
            break;
        };
        let lt = i + rel;

        // Skip HTML comments (`<!-- ... -->`).
        if bytes[lt..].starts_with(b"<!--") {
            i = find_subslice(&bytes[lt + 4..], b"-->").map_or(bytes.len(), |end| lt + 4 + end + 3);
            continue;
        }

        let after_lt = lt + 1;
        if let Some((tag_name, should_inject)) =
            match_raw_text_tag(&bytes[after_lt..], inject_styles)
        {
            let name_end = after_lt + tag_name.len();
            let Some((tag_end, has_nonce, self_closing)) = scan_open_tag(bytes, name_end) else {
                break;
            };
            if should_inject && !has_nonce {
                out.push_str(&html[last_copied..name_end]);
                out.push_str(" nonce=\"");
                out.push_str(nonce);
                out.push('"');
                last_copied = name_end;
            }
            i = tag_end + 1;
            if !self_closing {
                i = skip_until_close_tag(bytes, i, tag_name);
            }
            continue;
        }

        i = after_lt;
    }

    out.push_str(&html[last_copied..]);
    out
}

fn match_raw_text_tag(rest: &[u8], inject_styles: bool) -> Option<(&'static [u8], bool)> {
    for (name, inject) in [
        (b"script".as_slice(), true),
        (b"style".as_slice(), inject_styles),
        (b"textarea".as_slice(), false),
        (b"title".as_slice(), false),
    ] {
        if rest.len() > name.len()
            && rest[..name.len()].eq_ignore_ascii_case(name)
            && is_tag_name_delimiter(rest[name.len()])
        {
            return Some((name, inject));
        }
    }
    None
}

fn is_tag_name_delimiter(b: u8) -> bool {
    matches!(b, b' ' | b'\t' | b'\n' | b'\r' | 0x0c | b'>' | b'/')
}

/// Scans attributes of an opening HTML tag starting right after the tag name.
/// Returns `(gt_index, has_nonce_attr, self_closing)` or `None` if unclosed.
fn scan_open_tag(bytes: &[u8], mut i: usize) -> Option<(usize, bool, bool)> {
    let mut has_nonce = false;
    let mut self_closing = false;

    while i < bytes.len() {
        while i < bytes.len() && is_html_space(bytes[i]) {
            i += 1;
        }
        if i >= bytes.len() {
            return None;
        }
        if bytes[i] == b'>' {
            return Some((i, has_nonce, self_closing));
        }
        if bytes[i] == b'/' {
            self_closing = true;
            i += 1;
            continue;
        }
        self_closing = false;

        // Parse attribute name.
        let attr_start = i;
        while i < bytes.len() && !is_html_space(bytes[i]) && !matches!(bytes[i], b'=' | b'>' | b'/')
        {
            i += 1;
        }
        let attr_name = &bytes[attr_start..i];
        if attr_name.eq_ignore_ascii_case(b"nonce") {
            has_nonce = true;
        }

        // Skip whitespace before optional `=`.
        while i < bytes.len() && is_html_space(bytes[i]) {
            i += 1;
        }
        if i < bytes.len() && bytes[i] == b'=' {
            i += 1;
            while i < bytes.len() && is_html_space(bytes[i]) {
                i += 1;
            }
            if i >= bytes.len() {
                return None;
            }
            match bytes[i] {
                b'"' | b'\'' => {
                    let quote = bytes[i];
                    i += 1;
                    while i < bytes.len() && bytes[i] != quote {
                        i += 1;
                    }
                    if i < bytes.len() {
                        i += 1;
                    }
                }
                _ => {
                    while i < bytes.len() && !is_html_space(bytes[i]) && bytes[i] != b'>' {
                        i += 1;
                    }
                }
            }
        }
    }
    None
}

/// Advances past the raw text body of `tag_name` until after its closing
/// `</tag_name ...>` tag, or returns `bytes.len()` if unclosed.
fn skip_until_close_tag(bytes: &[u8], mut i: usize, tag_name: &[u8]) -> usize {
    while i < bytes.len() {
        let Some(rel) = bytes[i..].iter().position(|&b| b == b'<') else {
            return bytes.len();
        };
        let lt = i + rel;
        let close_start = lt + 2;
        if lt + 1 < bytes.len()
            && bytes[lt + 1] == b'/'
            && bytes.len() >= close_start + tag_name.len()
            && bytes[close_start..close_start + tag_name.len()].eq_ignore_ascii_case(tag_name)
        {
            let after_name = close_start + tag_name.len();
            if after_name < bytes.len() && is_tag_name_delimiter(bytes[after_name]) {
                return bytes[after_name..]
                    .iter()
                    .position(|&b| b == b'>')
                    .map_or(bytes.len(), |gt| after_name + gt + 1);
            }
        }
        i = lt + 1;
    }
    bytes.len()
}

fn is_html_space(b: u8) -> bool {
    matches!(b, b' ' | b'\t' | b'\n' | b'\r' | 0x0c)
}

fn find_subslice(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    haystack
        .windows(needle.len())
        .position(|window| window == needle)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashSet;

    fn sample_policy(nonce: bool, report_only: bool) -> FrontendCspPolicy {
        FrontendCspPolicy {
            directives: BTreeMap::from([
                ("default-src".into(), vec!["'self'".into()]),
                ("script-src".into(), vec!["'self'".into()]),
                (
                    "style-src".into(),
                    vec!["'self'".into(), "'unsafe-inline'".into()],
                ),
                ("frame-ancestors".into(), vec!["'none'".into()]),
            ]),
            report_only,
            nonce,
        }
    }

    #[test]
    fn generates_unique_high_entropy_base64_nonces() {
        let mut seen = HashSet::new();
        for _ in 0..64 {
            let nonce = generate_nonce().expect("nonce generation");
            assert_eq!(nonce.len(), 24, "18 random bytes encode to 24 base64 chars");
            assert!(
                nonce
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'+' || b == b'/')
            );
            assert!(seen.insert(nonce), "nonces must be unique across requests");
        }
    }

    #[test]
    fn injects_nonce_into_scripts_while_preserving_attributes_and_avoiding_duplicates() {
        let html = concat!(
            "<!doctype html><html><head>",
            "<!-- <script>commented()</script> -->",
            "<script data-theme-bootstrap>const s = '<script>fake</script>'; applyTheme();</script>",
            "<script type=\"module\" crossorigin src=\"/assets/index-abc12345.js\"></script>",
            "<script nonce=\"existing-keep\" defer src=\"/vendor.js\"></script>",
            "<script data-nonce=\"not-real\" data-expr=\"a > b\">ok()</script>",
            "<SCRIPT\n  async\n  src=\"/upper.js\"></SCRIPT>",
            "<scripture>not a script tag</scripture>",
            "<textarea><script>inside textarea</script></textarea>",
            "<title><script>inside title</script></title>",
            "<style>.a { color: red; }</style>",
            "</head><body></body></html>"
        );
        let injected = inject_html_nonce(html, "NONCE123", false);
        assert!(injected.contains("<!-- <script>commented()</script> -->"));
        assert!(injected.contains(
            "<script nonce=\"NONCE123\" data-theme-bootstrap>const s = '<script>fake</script>'; applyTheme();</script>"
        ));
        assert!(injected.contains(
            "<script nonce=\"NONCE123\" type=\"module\" crossorigin src=\"/assets/index-abc12345.js\"></script>"
        ));
        assert!(
            injected.contains("<script nonce=\"existing-keep\" defer src=\"/vendor.js\"></script>")
        );
        assert!(!injected.contains("nonce=\"NONCE123\" nonce=\"existing-keep\""));
        assert!(injected.contains(
            "<script nonce=\"NONCE123\" data-nonce=\"not-real\" data-expr=\"a > b\">ok()</script>"
        ));
        assert!(
            injected.contains("<SCRIPT nonce=\"NONCE123\"\n  async\n  src=\"/upper.js\"></SCRIPT>")
        );
        assert!(injected.contains("<scripture>not a script tag</scripture>"));
        assert!(injected.contains("<textarea><script>inside textarea</script></textarea>"));
        assert!(injected.contains("<title><script>inside title</script></title>"));
        assert!(injected.contains("<style>.a { color: red; }</style>"));
    }

    #[test]
    fn injects_style_nonce_only_when_enabled() {
        let html = "<style data-critical>body{margin:0}</style><script>x()</script>";
        let with_style = inject_html_nonce(html, "ABC", true);
        assert_eq!(
            with_style,
            "<style nonce=\"ABC\" data-critical>body{margin:0}</style><script nonce=\"ABC\">x()</script>"
        );
    }

    #[test]
    fn formats_header_with_auto_script_nonce_and_explicit_placeholders() {
        let auto = sample_policy(true, false);
        assert_eq!(auto.header_name(), "content-security-policy");
        assert_eq!(
            auto.header_value(Some("XYZ")),
            "default-src 'self'; frame-ancestors 'none'; script-src 'self' 'nonce-XYZ'; style-src 'self' 'unsafe-inline'"
        );

        let report_only = FrontendCspPolicy {
            directives: BTreeMap::from([
                ("default-src".into(), vec!["'self'".into()]),
                (
                    "script-src".into(),
                    vec!["'self'".into(), "'nonce'".into(), "'strict-dynamic'".into()],
                ),
                ("style-src".into(), vec!["'self'".into(), "'nonce'".into()]),
                ("upgrade-insecure-requests".into(), vec![]),
            ]),
            report_only: true,
            nonce: true,
        };
        assert_eq!(
            report_only.header_name(),
            "content-security-policy-report-only"
        );
        assert!(report_only.needs_style_nonce());
        assert_eq!(
            report_only.header_value(Some("XYZ")),
            "default-src 'self'; script-src 'self' 'nonce-XYZ' 'strict-dynamic'; style-src 'self' 'nonce-XYZ'; upgrade-insecure-requests"
        );

        // When script-src is omitted, inherit default-src (minus 'none') and append nonce.
        let default_only = FrontendCspPolicy {
            directives: BTreeMap::from([("default-src".into(), vec!["'self'".into()])]),
            report_only: false,
            nonce: true,
        };
        assert_eq!(
            default_only.header_value(Some("XYZ")),
            "default-src 'self'; script-src 'self' 'nonce-XYZ'"
        );
    }

    #[test]
    fn selects_prod_or_dev_policy_and_verifies_safety() {
        let prod = sample_policy(true, false);
        let dev = FrontendCspPolicy {
            directives: BTreeMap::from([
                ("default-src".into(), vec!["'self'".into()]),
                ("connect-src".into(), vec!["'self'".into(), "ws:".into()]),
            ]),
            report_only: true,
            nonce: true,
        };
        let csp = FrontendCsp {
            prod: prod.clone(),
            dev: Some(dev.clone()),
        };
        assert_eq!(csp.policy(false), &prod);
        assert_eq!(csp.policy(true), &dev);
        assert!(csp.verify().is_ok());

        let bad = FrontendCspPolicy {
            directives: BTreeMap::from([(
                "script-src".into(),
                vec!["'self'\r\nX-Injected: 1".into()],
            )]),
            report_only: false,
            nonce: false,
        };
        assert!(bad.verify().is_err());
    }
}
