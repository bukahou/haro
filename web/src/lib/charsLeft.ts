// 离字数上限不远时还能写几个字（超了是负的）；还早、不知道上限时是 null，不用显示。
// 按字数（码位）数，和服务端一样：一个表情在 JS 的 length 里算两个。只在长度到了附近才真的数，打字、粘贴很长的都不慢。
const nearRatio = 0.9;

export function charsLeft(text: string, max: number | undefined): number | null {
  if (!max || text.length < max * nearRatio) return null;
  let count = text.length;
  for (let at = 0; at < text.length - 1; at++) {
    if ((text.charCodeAt(at) & 0xfc00) === 0xd800 && (text.charCodeAt(at + 1) & 0xfc00) === 0xdc00) {
      count--;
      at++;
    }
  }
  return count < max * nearRatio ? null : max - count;
}
