import type { NextConfig } from "next";

// NEXT_PUBLIC_API_URL（App 接口的根地址）在构建时写进页面：跟部署有关，没有默认值。缺了 next build / next dev 直接失败，
// 不悄悄连一个错的地址。本地开发写在 .env.development.local（不提交）；镜像构建时用 --build-arg 传入。
if (!process.env.NEXT_PUBLIC_API_URL) {
  throw new Error("NEXT_PUBLIC_API_URL 没设：本地开发写进 .env.development.local，构建镜像要 --build-arg NEXT_PUBLIC_API_URL");
}

// 安全响应头。脚本只许本站的（Next 把页面数据写在内联脚本里，静态页面没法逐次加随机数，所以内联的要放行）；
// 能连的只有本站和接口 —— 万一有脚本混进来，也没法把 localStorage 里的令牌发到别处；不许别的网站把页面嵌进去。
// 开发时（next dev）热更新要 eval、要 WebSocket，不加。
const contentSecurityPolicy = [
  "default-src 'self'",
  "script-src 'self' 'unsafe-inline'",
  "style-src 'self' 'unsafe-inline'",
  "img-src 'self' blob: data:",
  "font-src 'self' data:",
  `connect-src 'self' ${new URL(process.env.NEXT_PUBLIC_API_URL).origin}`,
  "object-src 'none'",
  "base-uri 'self'",
  "form-action 'self'",
  "frame-ancestors 'none'",
].join("; ");

const securityHeaders = [
  ...(process.env.NODE_ENV === "production" ? [{ key: "Content-Security-Policy", value: contentSecurityPolicy }] : []),
  { key: "X-Content-Type-Options", value: "nosniff" },
  { key: "X-Frame-Options", value: "DENY" },
  { key: "Referrer-Policy", value: "strict-origin-when-cross-origin" },
];

// 合并掉的旧页：地址照样能打开，跳到现在的那一页（自己写的大段在「你」那一组）
const movedPages = [
  { source: "/chat/backstory", destination: "/me/memory" },
  { source: "/me/profile", destination: "/me/memory#you" },
];

const nextConfig: NextConfig = {
  redirects: async () => movedPages.map((page) => ({ ...page, permanent: false })),
  headers: async () => [{ source: "/:path*", headers: securityHeaders }],
  output: "standalone", // 镜像里只带运行要的文件（node server.js）
  poweredByHeader: false,
  agentRules: false, // next dev 不在仓里生成 AGENTS.md
};

export default nextConfig;
