package agent

// 本文件是 github.com/klauspost/reedsolomon v1.12.0 默认参数（Vandermonde 归一化编码矩阵）的最小兼容实现，
// 仅覆盖 kcp-go fec.go 用到的 Encode / ReconstructData 两个入口，以保持重建版“纯 Go 标准库”。
// GF(256)：本原多项式 0x11d，生成元 2；矩阵构造与 klauspost/reedsolomon 的 buildMatrix 一致
// （vandermonde 右乘左上 dataShards 方阵的逆）。已用 v1.12.0 输出逐字节对拍验证。

import "errors"

var (
	rsLog [256]byte
	rsExp [512]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		rsExp[i] = byte(x)
		rsLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		rsExp[i] = rsExp[i-255]
	}
}

func rsMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return rsExp[int(rsLog[a])+int(rsLog[b])]
}

func rsDiv(a, b byte) byte {
	if a == 0 {
		return 0
	}
	// b != 0
	return rsExp[(int(rsLog[a])+255-int(rsLog[b]))%255]
}

func rsPow(a byte, n int) byte {
	if n == 0 {
		return 1
	}
	if a == 0 {
		return 0
	}
	return rsExp[(int(rsLog[a])*n)%255]
}

func rsNewMatrix(rows, cols int) [][]byte {
	m := make([][]byte, rows)
	for i := range m {
		m[i] = make([]byte, cols)
	}
	return m
}

func rsIdentity(n int) [][]byte {
	m := rsNewMatrix(n, n)
	for i := 0; i < n; i++ {
		m[i][i] = 1
	}
	return m
}

func rsClone(m [][]byte) [][]byte {
	out := make([][]byte, len(m))
	for i := range m {
		out[i] = append([]byte(nil), m[i]...)
	}
	return out
}

func rsMultiply(left, right [][]byte) [][]byte {
	res := rsNewMatrix(len(left), len(right[0]))
	for r := range res {
		for c := range res[r] {
			var v byte
			for i := range left[r] {
				v ^= rsMul(left[r][i], right[i][c])
			}
			res[r][c] = v
		}
	}
	return res
}

func rsInvert(m [][]byte) ([][]byte, error) {
	n := len(m)
	a := rsClone(m)
	inv := rsIdentity(n)
	for col := 0; col < n; col++ {
		pivot := -1
		for r := col; r < n; r++ {
			if a[r][col] != 0 {
				pivot = r
				break
			}
		}
		if pivot < 0 {
			return nil, errors.New("rs: singular matrix")
		}
		if pivot != col {
			a[col], a[pivot] = a[pivot], a[col]
			inv[col], inv[pivot] = inv[pivot], inv[col]
		}
		p := a[col][col]
		if p != 1 {
			ip := rsDiv(1, p)
			for c := 0; c < n; c++ {
				a[col][c] = rsMul(a[col][c], ip)
				inv[col][c] = rsMul(inv[col][c], ip)
			}
		}
		for r := 0; r < n; r++ {
			if r == col || a[r][col] == 0 {
				continue
			}
			f := a[r][col]
			for c := 0; c < n; c++ {
				a[r][c] ^= rsMul(f, a[col][c])
				inv[r][c] ^= rsMul(f, inv[col][c])
			}
		}
	}
	return inv, nil
}

type rsEncoder interface {
	Encode(shards [][]byte) error
	ReconstructData(shards [][]byte) error
}

type rsCodec struct {
	dataShards   int
	parityShards int
	totalShards  int
	m            [][]byte // totalShards x dataShards（前 dataShards 行为单位阵）
}

func newRSCodec(dataShards, parityShards int) (rsEncoder, error) {
	if dataShards <= 0 || parityShards < 0 {
		return nil, errors.New("rs: invalid shard count")
	}
	total := dataShards + parityShards
	if total > 256 {
		return nil, errors.New("rs: too many shards")
	}
	r := &rsCodec{dataShards: dataShards, parityShards: parityShards, totalShards: total}
	if parityShards == 0 {
		return r, nil
	}
	// vandermonde(total, data)
	vm := rsNewMatrix(total, dataShards)
	for row := 0; row < total; row++ {
		for col := 0; col < dataShards; col++ {
			vm[row][col] = rsPow(byte(row), col)
		}
	}
	top := rsClone(vm[:dataShards])
	topInv, err := rsInvert(top)
	if err != nil {
		return nil, err
	}
	r.m = rsMultiply(vm, topInv)
	return r, nil
}

// rsCode: outputs[k] = XOR_j matrixRows[k][j] * inputs[j]（等长字节切片）
func rsCode(matrixRows, inputs, outputs [][]byte, byteCount int) {
	for k := range outputs {
		out := outputs[k]
		for i, in := range inputs {
			c := matrixRows[k][i]
			if c == 0 {
				continue
			}
			if c == 1 {
				for p := 0; p < byteCount; p++ {
					out[p] ^= in[p]
				}
				continue
			}
			lt := int(rsLog[c])
			for p := 0; p < byteCount; p++ {
				if in[p] != 0 {
					out[p] ^= rsExp[lt+int(rsLog[in[p]])]
				}
			}
		}
	}
}

func (r *rsCodec) Encode(shards [][]byte) error {
	if len(shards) != r.totalShards {
		return errors.New("rs: too few shards")
	}
	size := 0
	for _, s := range shards {
		if len(s) != 0 {
			size = len(s)
			break
		}
	}
	if size == 0 {
		return errors.New("rs: shard no data")
	}
	for _, s := range shards {
		if len(s) != size {
			return errors.New("rs: shard size mismatch")
		}
	}
	outputs := shards[r.dataShards:]
	for i := range outputs {
		// 兼容 Go 1.20（未内置 clear）
		for j := range outputs[i] {
			outputs[i][j] = 0
		}
	}
	rsCode(r.m[r.dataShards:], shards[:r.dataShards], outputs, size)
	return nil
}

func (r *rsCodec) ReconstructData(shards [][]byte) error {
	if len(shards) != r.totalShards {
		return errors.New("rs: too few shards")
	}
	size := 0
	present := 0
	dataPresent := 0
	for _, s := range shards {
		if len(s) != 0 {
			if size == 0 {
				size = len(s)
			} else if len(s) != size {
				return errors.New("rs: shard size mismatch")
			}
			present++
		}
	}
	if size == 0 {
		return errors.New("rs: shard no data")
	}
	for i := 0; i < r.dataShards; i++ {
		if len(shards[i]) != 0 {
			dataPresent++
		}
	}
	if dataPresent == r.dataShards {
		return nil
	}
	if present < r.dataShards {
		return errors.New("rs: too few shards")
	}
	subShards := make([][]byte, 0, r.dataShards)
	subMatrix := rsNewMatrix(r.dataShards, r.dataShards)
	row := 0
	for i := 0; i < r.totalShards && row < r.dataShards; i++ {
		if len(shards[i]) != 0 {
			subShards = append(subShards, shards[i])
			copy(subMatrix[row], r.m[i])
			row++
		}
	}
	inv, err := rsInvert(subMatrix)
	if err != nil {
		return err
	}
	for i := 0; i < r.dataShards; i++ {
		if len(shards[i]) != 0 {
			continue
		}
		if cap(shards[i]) >= size {
			shards[i] = shards[i][:size]
		} else {
			shards[i] = make([]byte, size)
		}
		// 兼容 Go 1.20（未内置 clear）
		for j := range shards[i] {
			shards[i][j] = 0
		}
		rsCode(inv[i:i+1], subShards, shards[i:i+1], size)
	}
	return nil
}
