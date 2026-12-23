"use client";

// 选图的按钮：一次能选几张。shoot = 直接开相机拍一张（只在用手指点的设备上显示：有的手机的选图界面里没有拍照）。
import clsx from "clsx";
import { useRef } from "react";

export const imageTypes = "image/jpeg,image/png,image/webp";

export function PictureInput({ onPick, label, className, disabled, shoot, single, children }: { onPick: (files: File[]) => void; label: string; className: string; disabled?: boolean; shoot?: boolean; single?: boolean; children: React.ReactNode }) {
  const input = useRef<HTMLInputElement>(null);
  return (
    <>
      <button type="button" className={clsx(className, shoot && "touch-only")} disabled={disabled} onClick={() => input.current?.click()} aria-label={label} title={label}>
        {children}
      </button>
      <input
        ref={input}
        type="file"
        accept={imageTypes}
        multiple={!shoot && !single}
        capture={shoot ? "environment" : undefined}
        hidden
        disabled={disabled}
        onChange={(event) => {
          const files = [...(event.target.files ?? [])];
          event.target.value = ""; // 同一张再选一次也算
          if (files.length) onPick(files);
        }}
      />
    </>
  );
}

// 拖进来、贴进来的里面，是图片的几个（是哪种图、要不要由服务端说）
export const imagesIn = (data: DataTransfer) => [...data.files].filter((file) => file.type.startsWith("image/"));
