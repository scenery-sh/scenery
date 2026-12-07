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

/// Marks a host-authored, validated frontend CSP header attached to a `Reply`
/// via `response.extensions()`.
///
/// The gateway uses this marker to avoid overlaying default API CSP headers on
/// frontend HTML responses and to preserve legitimate host-authored directives
/// (such as `https://api.scenery.sh`) across `attest()` header scrubbing.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct HostAuthoredCsp {
    pub name: &'static str,
    pub value: String,
}

/// Attaches a validated host-authored frontend CSP header and records it in
/// response extensions for downstream gateway handling.
pub(crate) fn attach_host_authored_csp(
    headers: &mut hyper::HeaderMap,
    extensions: &mut hyper::http::Extensions,
    policy: &FrontendCspPolicy,
    nonce: Option<&str>,
) {
    let name = policy.header_name();
    let value = policy.header_value(nonce);
    crate::host::header(headers, name, &value);
    extensions.insert(HostAuthoredCsp { name, value });
}

/// Convenience wrapper for `Reply` values where headers and extensions cannot
/// be borrowed mutably at the same time through `Response` methods.
pub(crate) fn attach_host_authored_csp_reply(
    reply: &mut crate::host::Reply,
    policy: &FrontendCspPolicy,
    nonce: Option<&str>,
) {
    let name = policy.header_name();
    let value = policy.header_value(nonce);
    crate::host::header(reply.headers_mut(), name, &value);
    reply
        .extensions_mut()
        .insert(HostAuthoredCsp { name, value });
}

fn is_nonce_placeholder_directive(name: &str) -> bool {
    matches!(
        name,
        "default-src" | "script-src" | "script-src-elem" | "style-src" | "style-src-elem"
    )
}

fn tokens_contain_nonce(tokens: &[String]) -> bool {
    tokens
        .iter()
        .any(|token| token.eq_ignore_ascii_case("'nonce'"))
}

fn tokens_are_none(tokens: &[String]) -> bool {
    tokens.len() == 1 && tokens[0].eq_ignore_ascii_case("'none'")
}

impl FrontendCspPolicy {
    fn effective_script_directive(&self) -> Option<(&'static str, &[String])> {
        for name in ["script-src-elem", "script-src", "default-src"] {
            if let Some(tokens) = self.directives.get(name) {
                return Some((name, tokens.as_slice()));
            }
        }
        None
    }

    fn effective_style_directive(&self) -> Option<(&'static str, &[String])> {
        for name in ["style-src-elem", "style-src", "default-src"] {
            if let Some(tokens) = self.directives.get(name) {
                return Some((name, tokens.as_slice()));
            }
        }
        None
    }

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
                    ensure!(
                        is_nonce_placeholder_directive(name),
                        "frontend CSP cannot use 'nonce' placeholder in non-element directive {name}"
                    );
                    has_placeholder = true;
                }
            }
        }
        ensure!(
            !has_placeholder || self.nonce,
            "frontend CSP uses 'nonce' placeholder without nonce enabled"
        );

        let script_elem = self.directives.get("script-src-elem");
        let script_src = self.directives.get("script-src");
        let style_elem = self.directives.get("style-src-elem");
        let style_src = self.directives.get("style-src");
        let default_src = self.directives.get("default-src");

        if script_src.is_some_and(|t| tokens_contain_nonce(t))
            && script_elem.is_some_and(|t| !tokens_contain_nonce(t))
        {
            anyhow::bail!(
                "frontend CSP uses shadowed 'nonce' placeholder in script-src while script-src-elem overrides it without 'nonce'"
            );
        }
        if style_src.is_some_and(|t| tokens_contain_nonce(t))
            && style_elem.is_some_and(|t| !tokens_contain_nonce(t))
        {
            anyhow::bail!(
                "frontend CSP uses shadowed 'nonce' placeholder in style-src while style-src-elem overrides it without 'nonce'"
            );
        }
        if default_src.is_some_and(|t| tokens_contain_nonce(t))
            && (script_elem.is_some() || script_src.is_some())
            && (style_elem.is_some() || style_src.is_some())
        {
            anyhow::bail!(
                "frontend CSP uses shadowed 'nonce' placeholder in default-src while both script and style directives override it"
            );
        }
        if self.nonce
            && let Some((effective_name, tokens)) = self.effective_script_directive()
        {
            ensure!(
                !tokens_are_none(tokens),
                "frontend CSP cannot enable nonce when effective script directive {effective_name} is ['none']"
            );
        }
        Ok(())
    }

    pub(crate) fn header_name(&self) -> &'static str {
        if self.report_only {
            "content-security-policy-report-only"
        } else {
            "content-security-policy"
        }
    }

    /// Returns true when the effective style-element directive (`style-src-elem`
    /// > `style-src` > `default-src`) explicitly declares the `'nonce'`
    /// placeholder so `<style>` elements also receive the request nonce.
    pub(crate) fn needs_style_nonce(&self) -> bool {
        self.nonce
            && self
                .effective_style_directive()
                .is_some_and(|(_, tokens)| tokens_contain_nonce(tokens))
    }

    /// Serializes the policy into an HTTP header value, substituting all
    /// `'nonce'` placeholders and auto-appending `'nonce-<value>'` to the
    /// effective script-element directive when it did not receive a nonce.
    pub(crate) fn header_value(&self, nonce: Option<&str>) -> String {
        let mut directives = self.directives.clone();
        if self.nonce
            && let Some(nonce_val) = nonce
        {
            let nonce_token = format!("'nonce-{nonce_val}'");
            let effective_script_has_placeholder = self
                .effective_script_directive()
                .is_some_and(|(_, tokens)| tokens_contain_nonce(tokens));
            for tokens in directives.values_mut() {
                for token in tokens.iter_mut() {
                    if token.eq_ignore_ascii_case("'nonce'") {
                        *token = nonce_token.clone();
                    }
                }
            }
            if !effective_script_has_placeholder {
                if let Some(script_src_elem) = directives.get_mut("script-src-elem") {
                    script_src_elem.push(nonce_token);
                } else if let Some(script_src) = directives.get_mut("script-src") {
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
/// tags when `inject_styles` is true), replacing any existing stale/empty `nonce`
/// attributes so every targeted element matches the per-request CSP header.
///
/// Automatic nonce rewriting is intended strictly for trusted `2xx` static or
/// managed Vite build shell HTML documents — never for untrusted or non-`2xx`
/// error HTML responses.
///
/// When `is_xhtml` is true (`application/xhtml+xml`, XML 1.0), `/>` self-closing
/// syntax is honored on `<script/>` and `<style/>` anywhere, XML comments
/// (`<!--...-->`), CDATA (`<![CDATA[...]]>`), and processing instructions
/// (`<?...?>`) are skipped, and HTML raw-text skipping is never entered.
///
/// When `is_xhtml` is false (HTML5), raw-text bodies of `script`, `style`,
/// `textarea`, `title`, `iframe`, `noembed`, `noframes`, and `xmp` are skipped
/// until their matching close tag, and `/>` self-closing is honored only inside
/// `<svg>` / `<math>` foreign content.
pub(crate) fn inject_html_nonce(
    html: &str,
    nonce: &str,
    inject_styles: bool,
    is_xhtml: bool,
) -> String {
    let bytes = html.as_bytes();
    let mut out = String::with_capacity(html.len() + 64);
    let mut last_copied = 0usize;
    let mut i = 0usize;
    let mut foreign_depth = 0usize;
    let mut xml_ns_stack: Vec<Vec<(Option<String>, String)>> = Vec::new();
    let mut nonce_spans: Vec<(usize, usize)> = Vec::new();
    let mut tag_ns_bindings: Vec<(Option<String>, String)> = Vec::new();

    while i < bytes.len() {
        let Some(rel) = bytes[i..].iter().position(|&b| b == b'<') else {
            break;
        };
        let lt = i + rel;

        // Skip comments (`<!-- ... -->`; HTML5 also allows abrupt `<!-->` and `<!--->`).
        if bytes[lt..].starts_with(b"<!--") {
            let after_open = lt + 4;
            if !is_xhtml && bytes[after_open..].starts_with(b">") {
                i = after_open + 1;
            } else if !is_xhtml && bytes[after_open..].starts_with(b"->") {
                i = after_open + 2;
            } else {
                i = find_subslice(&bytes[after_open..], b"-->")
                    .map_or(bytes.len(), |end| after_open + end + 3);
            }
            continue;
        }

        // Skip CDATA sections (`<![CDATA[ ... ]]>`).
        if bytes[lt..].starts_with(b"<![CDATA[") {
            let after_open = lt + 9;
            i = find_subslice(&bytes[after_open..], b"]]>")
                .map_or(bytes.len(), |end| after_open + end + 3);
            continue;
        }

        let after_lt = lt + 1;
        if after_lt >= bytes.len() {
            break;
        }

        // Skip processing instructions (`<?...?>` in XML, `<?...>` in HTML5) and declarations (`<!...>`).
        if bytes[after_lt] == b'?' {
            i = if is_xhtml {
                let after_open = after_lt + 1;
                find_subslice(&bytes[after_open..], b"?>")
                    .map_or(bytes.len(), |end| after_open + end + 2)
            } else {
                bytes[after_lt..]
                    .iter()
                    .position(|&b| b == b'>')
                    .map_or(bytes.len(), |gt| after_lt + gt + 1)
            };
            continue;
        }
        if bytes[after_lt] == b'!' {
            i = bytes[after_lt..]
                .iter()
                .position(|&b| b == b'>')
                .map_or(bytes.len(), |gt| after_lt + gt + 1);
            continue;
        }

        // Skip end tags (`</...>`) and track leaving foreign content in HTML5.
        if bytes[after_lt] == b'/' {
            let name_start = after_lt + 1;
            let mut name_end = name_start;
            while name_end < bytes.len() && !is_tag_name_delimiter(bytes[name_end]) {
                name_end += 1;
            }
            if is_xhtml {
                xml_ns_stack.pop();
            } else {
                let close_name = &bytes[name_start..name_end];
                if (close_name.eq_ignore_ascii_case(b"svg")
                    || close_name.eq_ignore_ascii_case(b"math"))
                    && foreign_depth > 0
                {
                    foreign_depth -= 1;
                }
            }
            i = bytes[name_end..]
                .iter()
                .position(|&b| b == b'>')
                .map_or(bytes.len(), |gt| name_end + gt + 1);
            continue;
        }

        // Only ASCII alphabetic characters start an HTML/SVG/XHTML opening tag name.
        if !bytes[after_lt].is_ascii_alphabetic() {
            i = after_lt;
            continue;
        }

        let mut name_end = after_lt + 1;
        while name_end < bytes.len() && !is_tag_name_delimiter(bytes[name_end]) {
            name_end += 1;
        }
        let tag_name = &bytes[after_lt..name_end];
        let (is_script_candidate, is_style_candidate) = if is_xhtml {
            let local = xml_local_name(tag_name);
            (local == b"script", local == b"style")
        } else {
            (
                tag_name.eq_ignore_ascii_case(b"script"),
                tag_name.eq_ignore_ascii_case(b"style"),
            )
        };
        let is_html_raw_text = !is_xhtml
            && (is_script_candidate || is_style_candidate || is_html_raw_text_element(tag_name));

        nonce_spans.clear();
        tag_ns_bindings.clear();
        let collect_nonces = is_script_candidate || (is_style_candidate && inject_styles);
        let Some((tag_end, self_closing)) = scan_open_tag(
            bytes,
            name_end,
            collect_nonces.then_some(&mut nonce_spans),
            is_xhtml.then_some(&mut tag_ns_bindings),
        ) else {
            break;
        };

        let should_inject = if is_xhtml {
            let ns_ok = collect_nonces
                && is_xhtml_or_svg_namespace(tag_name, &tag_ns_bindings, &xml_ns_stack);
            if !self_closing {
                xml_ns_stack.push(std::mem::take(&mut tag_ns_bindings));
            }
            ns_ok
        } else {
            if (tag_name.eq_ignore_ascii_case(b"svg") || tag_name.eq_ignore_ascii_case(b"math"))
                && !self_closing
            {
                foreign_depth += 1;
            }
            collect_nonces
        };

        if should_inject {
            out.push_str(&html[last_copied..name_end]);
            out.push_str(" nonce=\"");
            out.push_str(nonce);
            out.push('"');
            let mut cursor = name_end;
            for (idx, &(span_start, span_end)) in nonce_spans.iter().enumerate() {
                if span_start > cursor {
                    out.push_str(&html[cursor..span_start]);
                }
                let next_start = nonce_spans.get(idx + 1).map(|&(s, _)| s);
                if next_start != Some(span_end)
                    && span_end < tag_end
                    && !is_html_space(bytes[span_end])
                    && bytes[span_end] != b'>'
                    && bytes[span_end] != b'/'
                    && !out
                        .ends_with(|c: char| matches!(c, ' ' | '\t' | '\n' | '\r' | '\x0c' | '/'))
                {
                    out.push(' ');
                }
                cursor = span_end;
            }
            last_copied = cursor;
        }

        i = tag_end + 1;
        if is_html_raw_text && !(self_closing && foreign_depth > 0) {
            i = skip_until_close_tag(bytes, i, tag_name);
        }
    }

    out.push_str(&html[last_copied..]);
    out
}

fn is_html_raw_text_element(tag_name: &[u8]) -> bool {
    tag_name.eq_ignore_ascii_case(b"textarea")
        || tag_name.eq_ignore_ascii_case(b"title")
        || tag_name.eq_ignore_ascii_case(b"iframe")
        || tag_name.eq_ignore_ascii_case(b"noembed")
        || tag_name.eq_ignore_ascii_case(b"noframes")
        || tag_name.eq_ignore_ascii_case(b"xmp")
}

fn is_tag_name_delimiter(b: u8) -> bool {
    matches!(b, b' ' | b'\t' | b'\n' | b'\r' | 0x0c | b'>' | b'/')
}

/// Scans attributes of an opening HTML/SVG tag starting right after the tag
/// name. Returns `(gt_index, self_closing)` or `None` if unclosed.
/// When `nonce_spans` is `Some`, appends `(ws_start, attr_end)` byte ranges
/// for every `nonce` attribute so callers can replace stale values cleanly.
const XHTML_NAMESPACE: &str = "http://www.w3.org/1999/xhtml";
const SVG_NAMESPACE: &str = "http://www.w3.org/2000/svg";

fn xml_split_qname(tag_name: &[u8]) -> (Option<&[u8]>, &[u8]) {
    if let Some(colon) = tag_name.iter().position(|&b| b == b':') {
        (Some(&tag_name[..colon]), &tag_name[colon + 1..])
    } else {
        (None, tag_name)
    }
}

fn xml_local_name(tag_name: &[u8]) -> &[u8] {
    xml_split_qname(tag_name).1
}

fn is_xhtml_or_svg_namespace(
    tag_name: &[u8],
    current_bindings: &[(Option<String>, String)],
    stack: &[Vec<(Option<String>, String)>],
) -> bool {
    let (prefix_opt, _) = xml_split_qname(tag_name);
    let prefix_str = prefix_opt.and_then(|p| std::str::from_utf8(p).ok());
    if prefix_opt.is_some() && prefix_str.is_none() {
        return false;
    }
    fn find_in<'a>(
        bindings: &'a [(Option<String>, String)],
        prefix_str: Option<&str>,
    ) -> Option<&'a str> {
        bindings
            .iter()
            .rev()
            .find(|(k, _)| k.as_deref() == prefix_str)
            .map(|(_, v)| v.as_str())
    }
    let resolved = find_in(current_bindings, prefix_str)
        .or_else(|| stack.iter().rev().find_map(|frame| find_in(frame, prefix_str)));
    match resolved {
        Some(ns) => ns == XHTML_NAMESPACE || ns == SVG_NAMESPACE,
        // Plain unprefixed XHTML fragments without an explicit xmlns attribute
        // default to XHTML, whereas an unbound prefix is never XHTML/SVG.
        None => prefix_opt.is_none(),
    }
}

fn scan_open_tag(
    bytes: &[u8],
    mut i: usize,
    mut nonce_spans: Option<&mut Vec<(usize, usize)>>,
    mut ns_bindings: Option<&mut Vec<(Option<String>, String)>>,
) -> Option<(usize, bool)> {
    let mut self_closing = false;

    while i < bytes.len() {
        let ws_start = i;
        while i < bytes.len() && is_html_space(bytes[i]) {
            i += 1;
        }
        if i >= bytes.len() {
            return None;
        }
        if bytes[i] == b'>' {
            return Some((i, self_closing));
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
        let is_nonce = attr_name.eq_ignore_ascii_case(b"nonce");
        let mut attr_end = i;
        let mut value_span: Option<(usize, usize)> = None;

        // Skip whitespace before optional `=`.
        let after_name = i;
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
                    let val_start = i;
                    while i < bytes.len() && bytes[i] != quote {
                        i += 1;
                    }
                    if i >= bytes.len() {
                        return None;
                    }
                    value_span = Some((val_start, i));
                    i += 1;
                }
                _ => {
                    let val_start = i;
                    while i < bytes.len() && !is_html_space(bytes[i]) && bytes[i] != b'>' {
                        i += 1;
                    }
                    value_span = Some((val_start, i));
                }
            }
            attr_end = i;
        } else {
            i = after_name;
        }

        if is_nonce && let Some(spans) = nonce_spans.as_deref_mut() {
            spans.push((ws_start, attr_end));
        }
        if let Some(bindings) = ns_bindings.as_deref_mut()
            && let Some((val_start, val_end)) = value_span
            && let Ok(val) = std::str::from_utf8(&bytes[val_start..val_end])
        {
            if attr_name == b"xmlns" {
                bindings.push((None, val.to_owned()));
            } else if let Some(prefix) = attr_name.strip_prefix(b"xmlns:")
                && !prefix.is_empty()
                && let Ok(prefix_str) = std::str::from_utf8(prefix)
            {
                bindings.push((Some(prefix_str.to_owned()), val.to_owned()));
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
    fn injects_nonce_into_scripts_replacing_stale_nonces_and_preserving_other_attributes() {
        let html = concat!(
            "<!doctype html><html><head>",
            "<!-- <script>commented()</script> -->",
            "<script data-theme-bootstrap>const s = '<script>fake</script>'; applyTheme();</script>",
            "<script type=\"module\" crossorigin src=\"/assets/index-abc12345.js\"></script>",
            "<script nonce=\"existing-stale\" defer src=\"/vendor.js\"></script>",
            "<script defer nonce=\"\" nonce='dup' src=\"/empty.js\"></script>",
            "<script nonce src=\"/bool.js\"></script>",
            "<script data-nonce=\"not-real\" data-expr=\"a > b\">ok()</script>",
            "<SCRIPT\n  async\n  src=\"/upper.js\"></SCRIPT>",
            "<scripture>not a script tag</scripture>",
            "<textarea><script>inside textarea</script></textarea>",
            "<title><script>inside title</script></title>",
            "<style nonce=\"keep-when-style-off\">.a { color: red; }</style>",
            "</head><body></body></html>"
        );
        let injected = inject_html_nonce(html, "NONCE123", false, false);
        assert!(injected.contains("<!-- <script>commented()</script> -->"));
        assert!(injected.contains(
            "<script nonce=\"NONCE123\" data-theme-bootstrap>const s = '<script>fake</script>'; applyTheme();</script>"
        ));
        assert!(injected.contains(
            "<script nonce=\"NONCE123\" type=\"module\" crossorigin src=\"/assets/index-abc12345.js\"></script>"
        ));
        assert!(
            injected.contains("<script nonce=\"NONCE123\" defer src=\"/vendor.js\"></script>"),
            "{injected}"
        );
        assert!(!injected.contains("existing-stale"), "{injected}");
        assert!(
            injected.contains("<script nonce=\"NONCE123\" defer src=\"/empty.js\"></script>"),
            "{injected}"
        );
        assert!(!injected.contains("nonce=\"\""), "{injected}");
        assert!(!injected.contains("nonce='dup'"), "{injected}");
        assert!(
            injected.contains("<script nonce=\"NONCE123\" src=\"/bool.js\"></script>"),
            "{injected}"
        );
        assert!(injected.contains(
            "<script nonce=\"NONCE123\" data-nonce=\"not-real\" data-expr=\"a > b\">ok()</script>"
        ));
        assert!(
            injected.contains("<SCRIPT nonce=\"NONCE123\"\n  async\n  src=\"/upper.js\"></SCRIPT>")
        );
        assert!(injected.contains("<scripture>not a script tag</scripture>"));
        assert!(injected.contains("<textarea><script>inside textarea</script></textarea>"));
        assert!(injected.contains("<title><script>inside title</script></title>"));
        assert!(
            injected.contains("<style nonce=\"keep-when-style-off\">.a { color: red; }</style>")
        );
    }

    #[test]
    fn html5_scanner_preserves_attributes_cdata_and_distinguishes_html_vs_svg_self_closing() {
        let attr_html = "<div title=\"<script>x</script>\"><script>real()</script></div>";
        assert_eq!(
            inject_html_nonce(attr_html, "N1", false, false),
            "<div title=\"<script>x</script>\"><script nonce=\"N1\">real()</script></div>"
        );

        // In HTML namespace, `<script src="a.js" />` is NOT self-closing:
        // everything until `</script>` is raw script text.
        let html_slash =
            "<script src=\"a.js\" /><script>inside()</script></script><script>after()</script>";
        assert_eq!(
            inject_html_nonce(html_slash, "N2", false, false),
            "<script nonce=\"N2\" src=\"a.js\" /><script>inside()</script></script><script nonce=\"N2\">after()</script>"
        );

        // Inside `<svg>` foreign content, `<script ... />` IS self-closing,
        // and CDATA sections are skipped intact.
        let svg_html = "<svg><![CDATA[<script>cdata()</script>]]><script href=\"a.js\" /><script>ok()</script></svg>";
        assert_eq!(
            inject_html_nonce(svg_html, "N3", false, false),
            "<svg><![CDATA[<script>cdata()</script>]]><script nonce=\"N3\" href=\"a.js\" /><script nonce=\"N3\">ok()</script></svg>"
        );
    }

    #[test]
    fn injects_style_nonce_only_when_enabled_and_replaces_stale_style_nonce() {
        let html = "<style nonce=\"old\" data-critical>body{margin:0}</style><script>x()</script>";
        let with_style = inject_html_nonce(html, "ABC", true, false);
        assert_eq!(
            with_style,
            "<style nonce=\"ABC\" data-critical>body{margin:0}</style><script nonce=\"ABC\">x()</script>"
        );
    }

    #[test]
    fn xhtml_mode_honors_self_closing_scripts_and_skips_xml_comments_cdata_and_pis() {
        let xhtml = concat!(
            "<?xml version=\"1.0\"?>",
            "<?pi <script>ignored()</script> ?>",
            "<!-- <script>comment()</script> -->",
            "<html xmlns=\"http://www.w3.org/1999/xhtml\"><head>",
            "<script src=\"/a.js\" /><script>run()</script>",
            "<style href=\"/s.css\" /><style>body{}</style>",
            "<script><![CDATA[const s = \"</script><script>cdata()</script>\";]]></script>",
            "</head><body>",
            "<iframe><script>inIframe()</script></iframe>",
            "<textarea><script>inTextarea()</script></textarea>",
            "</body></html>"
        );
        let injected = inject_html_nonce(xhtml, "X1", true, true);
        assert!(
            injected.contains("<?pi <script>ignored()</script> ?>"),
            "{injected}"
        );
        assert!(
            injected.contains("<!-- <script>comment()</script> -->"),
            "{injected}"
        );
        assert!(
            injected.contains(
                "<script nonce=\"X1\" src=\"/a.js\" /><script nonce=\"X1\">run()</script>"
            ),
            "{injected}"
        );
        assert!(
            injected.contains(
                "<style nonce=\"X1\" href=\"/s.css\" /><style nonce=\"X1\">body{}</style>"
            ),
            "{injected}"
        );
        assert!(
            injected.contains("<script nonce=\"X1\"><![CDATA[const s = \"</script><script>cdata()</script>\";]]></script>"),
            "{injected}"
        );
        assert!(
            injected.contains("<iframe><script nonce=\"X1\">inIframe()</script></iframe>"),
            "{injected}"
        );
        assert!(
            injected.contains("<textarea><script nonce=\"X1\">inTextarea()</script></textarea>"),
            "{injected}"
        );
    }

    #[test]
    fn html5_mode_skips_raw_text_elements_iframe_noembed_noframes_and_xmp() {
        let html = concat!(
            "<iframe><script>fallback</script></iframe>",
            "<noembed><script>noembed</script></noembed>",
            "<noframes><script>noframes</script></noframes>",
            "<xmp><script>xmp</script></xmp>",
            "<script>real()</script>"
        );
        assert_eq!(
            inject_html_nonce(html, "H1", false, false),
            concat!(
                "<iframe><script>fallback</script></iframe>",
                "<noembed><script>noembed</script></noembed>",
                "<noframes><script>noframes</script></noframes>",
                "<xmp><script>xmp</script></xmp>",
                "<script nonce=\"H1\">real()</script>"
            )
        );
    }

    #[test]
    fn formats_header_with_effective_element_directives_and_independent_style_placeholders() {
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

        // When script-src-elem is present, auto-nonce targets script-src-elem (not script-src).
        let script_elem = FrontendCspPolicy {
            directives: BTreeMap::from([
                ("default-src".into(), vec!["'self'".into()]),
                ("script-src".into(), vec!["'none'".into()]),
                (
                    "script-src-elem".into(),
                    vec!["'self'".into(), "https://cdn.example".into()],
                ),
            ]),
            report_only: false,
            nonce: true,
        };
        assert!(script_elem.verify().is_ok());
        assert!(!script_elem.needs_style_nonce());
        assert_eq!(
            script_elem.header_value(Some("XYZ")),
            "default-src 'self'; script-src 'none'; script-src-elem 'self' https://cdn.example 'nonce-XYZ'"
        );

        // Style-only `'nonce'` placeholder still auto-appends nonce to effective script directive.
        let style_only_placeholder = FrontendCspPolicy {
            directives: BTreeMap::from([
                ("default-src".into(), vec!["'self'".into()]),
                ("script-src".into(), vec!["'self'".into()]),
                (
                    "style-src-elem".into(),
                    vec!["'self'".into(), "'nonce'".into()],
                ),
            ]),
            report_only: false,
            nonce: true,
        };
        assert!(style_only_placeholder.verify().is_ok());
        assert!(style_only_placeholder.needs_style_nonce());
        assert_eq!(
            style_only_placeholder.header_value(Some("XYZ")),
            "default-src 'self'; script-src 'self' 'nonce-XYZ'; style-src-elem 'self' 'nonce-XYZ'"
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

        // `'nonce'` in default-src applies to style when only script-src overrides default-src.
        let default_nonce_for_style = FrontendCspPolicy {
            directives: BTreeMap::from([
                (
                    "default-src".into(),
                    vec!["'self'".into(), "'nonce'".into()],
                ),
                ("script-src".into(), vec!["'self'".into()]),
            ]),
            report_only: false,
            nonce: true,
        };
        assert!(default_nonce_for_style.verify().is_ok());
        assert!(default_nonce_for_style.needs_style_nonce());
        assert_eq!(
            default_nonce_for_style.header_value(Some("XYZ")),
            "default-src 'self' 'nonce-XYZ'; script-src 'self' 'nonce-XYZ'"
        );
    }

    #[test]
    fn verify_rejects_ineffective_non_element_shadowed_and_none_nonce_policies() {
        let invalid_cases = [
            // Non-element directive
            BTreeMap::from([("img-src".into(), vec!["'self'".into(), "'nonce'".into()])]),
            BTreeMap::from([("script-src-attr".into(), vec!["'nonce'".into()])]),
            // Shadowed script-src placeholder
            BTreeMap::from([
                ("script-src".into(), vec!["'self'".into(), "'nonce'".into()]),
                ("script-src-elem".into(), vec!["'self'".into()]),
            ]),
            // Shadowed style-src placeholder
            BTreeMap::from([
                ("style-src".into(), vec!["'self'".into(), "'nonce'".into()]),
                ("style-src-elem".into(), vec!["'self'".into()]),
            ]),
            // Shadowed default-src placeholder
            BTreeMap::from([
                (
                    "default-src".into(),
                    vec!["'self'".into(), "'nonce'".into()],
                ),
                ("script-src".into(), vec!["'self'".into()]),
                ("style-src".into(), vec!["'self'".into()]),
            ]),
            // Effective script directive is ['none']
            BTreeMap::from([
                ("script-src".into(), vec!["'self'".into()]),
                ("script-src-elem".into(), vec!["'none'".into()]),
            ]),
            BTreeMap::from([("default-src".into(), vec!["'none'".into()])]),
        ];
        for directives in invalid_cases {
            let policy = FrontendCspPolicy {
                directives,
                report_only: false,
                nonce: true,
            };
            assert!(
                policy.verify().is_err(),
                "expected policy verification failure for {:?}",
                policy.directives
            );
        }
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

    #[test]
    fn xhtml_namespace_prefixed_script_and_style_receive_nonce() {
        let doc = concat!(
            "<h:html xmlns:h=\"http://www.w3.org/1999/xhtml\" xmlns:x=\"https://example.com/custom\">",
            "<h:head>",
            "<h:style>body{margin:0}</h:style>",
            "<h:script src=\"/a.js\" />",
            "<h:script>boot()</h:script>",
            "<x:script>notXhtml()</x:script>",
            "</h:head></h:html>"
        );
        let injected = inject_html_nonce(doc, "XHTML123", true, true);
        assert!(injected.contains("<h:style nonce=\"XHTML123\">body{margin:0}</h:style>"));
        assert!(injected.contains("<h:script nonce=\"XHTML123\" src=\"/a.js\" />"));
        assert!(injected.contains("<h:script nonce=\"XHTML123\">boot()</h:script>"));
        assert!(
            injected.contains("<x:script>notXhtml()</x:script>"),
            "non-XHTML custom namespace element must not receive nonce: {injected}"
        );
    }
}
