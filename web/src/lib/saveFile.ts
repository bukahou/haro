// 把取回来的内容存成文件。别人写的文件里可能藏着网页代码：⛔ 不在这个网址下面打开，一律当成没有类型的数据下载。
const keepMillis = 60_000; // 有的浏览器点了以后过一会儿才来读

export function saveFile(content: Blob, name: string) {
  const address = URL.createObjectURL(new Blob([content], { type: "application/octet-stream" }));
  const link = document.createElement("a");
  link.href = address;
  link.download = name;
  link.click();
  setTimeout(() => URL.revokeObjectURL(address), keepMillis);
}
