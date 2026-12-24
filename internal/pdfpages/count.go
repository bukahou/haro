package pdfpages

import (
	"context"
	"errors"
	"io"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// countIn 在这个进程里数（只由 RunIfCounter 用）。
func countIn(file io.ReadSeeker) (int, error) {
	config := model.NewStatelessConfiguration() // 不在主目录里建它的配置文件
	config.ValidationMode = model.ValidationRelaxed
	config.Limits.MaxDecodeBytes = 32 << 20
	config.Limits.MaxObjectCount = 500_000
	parsed, err := api.ReadContext(context.Background(), file, config)
	if err != nil {
		if errors.Is(err, pdfcpu.ErrEncrypted) || errors.Is(err, pdfcpu.ErrWrongPassword) || errors.Is(err, pdfcpu.ErrPermissionDenied) || errors.Is(err, pdfcpu.ErrOwnerPasswordRequired) {
			return 0, ErrEncrypted
		}
		return 0, err
	}
	if parsed.Encrypt != nil { // 空密码打得开的也不收：模型那边只收没加密的
		return 0, ErrEncrypted
	}
	root, err := parsed.Pages()
	if err != nil {
		return 0, err
	}
	pages, seen := 0, map[int]bool{}
	waiting := types.Array{*root}
	for len(waiting) > 0 && pages < MaxPages {
		next := waiting[len(waiting)-1]
		waiting = waiting[:len(waiting)-1]
		if at, ok := next.(types.IndirectRef); ok {
			if number := at.ObjectNumber.Value(); seen[number] { // 自己指着自己的
				continue
			} else {
				seen[number] = true
			}
		}
		node, err := parsed.DereferenceDict(next)
		if err != nil || node == nil {
			continue // 坏的一页：别的照数
		}
		children, isBranch := node.Find("Kids")
		if !isBranch {
			pages++
			continue
		}
		if kids, err := parsed.DereferenceArray(children); err == nil {
			waiting = append(waiting, kids...)
		}
	}
	return pages, nil
}
