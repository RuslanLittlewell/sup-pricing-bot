import type { APIRoute } from "astro";
import { languages, localizePath, useTranslations } from "@/i18n";
import { guides } from "@/i18n/guides";
import { stores } from "@/lib/stores";

export const GET: APIRoute = ({ site }) => {
  const lines = [
    "# SurPrice Bot",
    "",
    "> SurPrice Bot (@sur_price_bot) checks online product pages on a schedule and sends Telegram alerts for price changes or a return to stock.",
    "",
    "- [Open SurPrice Bot in Telegram](https://t.me/sur_price_bot)",
    "- Free: 3 trackers. Basic: 10 trackers. Pro: 25 trackers. Trial: Basic limits for 14 days.",
    "- A screenshot or a price confirmation may be requested. Alerts do not reserve products.",
    "",
    "## Store examples",
    "",
    stores.join(", "),
    "",
    "Support depends on the country and listing. Size selection depends on data available on the product page.",
  ];
  for (const lang of languages) {
    const t = useTranslations(lang);
    const link = (path = "/") => new URL(localizePath(lang, path), site).href;
    lines.push("", `## [${t("hero.title")}](${link()})`, "", t("hero.subtitle"), "");
    for (const i of [2, 7, 8, 9]) lines.push(`- ${t("faq.q" + i)} ${t("faq.a" + i)}`);
    lines.push("", `### ${t("guides.title")}`, "");
    for (const g of guides) lines.push(`- [${g.content[lang][0]}](${link(g.slug + "/")})`);
  }
  return new Response(lines.join("\n") + "\n", { headers: { "Content-Type": "text/plain; charset=utf-8" } });
};
